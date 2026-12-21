package resolvers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gonstruct/core/cache"
	"github.com/gonstruct/core/config"
	"github.com/gonstruct/core/otel"
	"github.com/gonstruct/core/queueing/job"
	redisconnection "github.com/gonstruct/core/redis"

	"github.com/rs/zerolog/log"

	"github.com/hibiken/asynq"
)

type Redis struct {
	Client     asynq.Client
	Connection RedisClient
	Cache      *cache.Cache
	Config     config.Queue
}

func (e *Redis) Dispatch(ctx context.Context, constructor job.Job, queue string, delay ...time.Duration) error {
	payload, err := json.Marshal(constructor)
	if err != nil {
		return err
	}

	retention := time.Hour * 24
	if option, hasCustomRetention := constructor.(job.JobWithRetention); hasCustomRetention {
		retention = option.Retention()
	}

	options := []asynq.Option{
		asynq.Retention(retention),
	}

	debounceable, isDebounceable := constructor.(job.JobWithDebounce)

	if !isDebounceable && len(delay) > 0 && delay[0] > 0 {
		options = append(options, asynq.ProcessIn(delay[0]))
	}

	if option, hasCustomTries := constructor.(job.JobWithTries); hasCustomTries {
		options = append(options, asynq.MaxRetry(option.Tries()-1))
	}

	options = append(options, asynq.Queue(queue))

	if option, hasWithoutOverlapping := constructor.(job.JobWithoutOverlapping); hasWithoutOverlapping {
		options = append(options, asynq.TaskID(option.Unique()))
	}

	if isDebounceable {
		dispatch := job.PrepareDebounceDispatch(context.Background(), e.Cache, debounceable)
		options = append(options, asynq.TaskID(dispatch.Token))
		if dispatch.Delay > 0 {
			options = append(options, asynq.ProcessIn(dispatch.Delay))
		}
	}

	_, err = e.Client.Enqueue(asynq.NewTaskWithHeaders(constructor.Name(), payload, otel.Carrier(ctx)), options...)
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		// The same job is waiting already: one is enough. Expected, not a fault.
		log.Debug().Msgf("Skipping duplicate job: %s", constructor.Name())
		return nil
	}

	return err
}

func (e *Redis) Consume(jobs map[string]job.Job, groups map[string]string) error {
	handler := asynq.NewServeMux()

	for _, jobHandler := range jobs {
		_, isDebounceableHandler := jobHandler.(job.JobWithDebounce)
		_, hasOverlapGuard := jobHandler.(job.JobWithoutOverlapping)
		if isDebounceableHandler && hasOverlapGuard {
			log.Warn().Str("job", jobHandler.Name()).Msg("[queueing] JobWithDebounce and JobWithoutOverlapping should not be combined; debounce will win")
		}

		handler.HandleFunc(jobHandler.Name(), func(ctx context.Context, task *asynq.Task) error {
			constructed, err := jobHandler.Construct(task.Payload())
			if err != nil {
				return fmt.Errorf("[queueing] failed to construct job %s: %w", task.Type(), err)
			}

			if debounceable, isDebounceable := constructed.(job.JobWithDebounce); isDebounceable && e.Cache != nil {
				myToken, _ := asynq.GetTaskID(ctx)
				storedToken, found, lookupErr := e.Cache.Get(ctx, job.DebounceCachePrefix+debounceable.DebounceKey())
				switch {
				case lookupErr != nil:
					log.Warn().Ctx(ctx).Err(lookupErr).Str("task", task.Type()).Msg("[queueing] debounce: cache lookup failed, executing fail-open")
				case !found:
					log.Debug().Ctx(ctx).Str("task", task.Type()).Msg("[queueing] debounce: token missing, executing fail-open")
				case storedToken != myToken:
					log.Info().Ctx(ctx).Str("task", task.Type()).Msg("[queueing] debounce: superseded by newer dispatch, discarding")
					return asynq.RevokeTask // We silently drop the task instead of returning nil (nil means completed which isn't true)
				}
				ctx = job.WithDebounceToken(ctx, myToken)
			}

			shouldContinue, err := job.Execute(otel.Dispatched(ctx, task.Headers()), constructed)
			if !shouldContinue {
				// The job chose to stop: a decision, not a fault.
				log.Debug().Ctx(ctx).Str("task", task.Type()).Msg("[queueing] middleware requested dontRelease, revoking task")
				return asynq.RevokeTask
			}

			if failErr, ok := job.AsFail(err); ok {
				log.Error().Ctx(ctx).Err(failErr).Str("task", task.Type()).Msg("[queueing] fail directive requested, skipping retries")
				return fmt.Errorf("%w: %v", asynq.SkipRetry, failErr)
			}

			return err
		})
	}

	planned, err := Servers(jobs, groups, e.Config)
	if err != nil {
		return err
	}
	servers := make([]*asynq.Server, 0, len(planned))
	for _, server := range planned {
		log.Info().Msgf("[queueing] %s: %d workers for %v", server.Name, server.Concurrency, server.Queues)
		servers = append(servers, asynq.NewServer(e.Connection, e.config(jobs, server)))
	}

	return serve(servers, Registered(handler, jobs))
}

// Registered hands each task to handler, but a task of a type no job is
// registered for fails at once, without retries: retrying it cannot find
// a job either.
func Registered(handler asynq.Handler, jobs map[string]job.Job) asynq.Handler {
	return asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		if _, ok := jobs[task.Type()]; !ok {
			return fmt.Errorf("%w: no job is registered for task %s", asynq.SkipRetry, task.Type())
		}

		return handler.ProcessTask(ctx, task)
	})
}

// serve runs the servers until SIGTERM or SIGINT, then shuts them down.
// SIGTSTP stops them taking new jobs. This mirrors asynq's Server.Run.
func serve(servers []*asynq.Server, handler asynq.Handler) error {
	started := make([]Stoppable, 0, len(servers))
	defer func() { Shutdown(started) }()
	for _, server := range servers {
		if err := server.Start(handler); err != nil {
			return err
		}
		started = append(started, server)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGTSTP)
	defer signal.Stop(signals)
	for received := range signals {
		if received != syscall.SIGTSTP {
			return nil
		}
		for _, server := range started {
			server.Stop()
		}
	}

	return nil
}

// Stoppable is what Shutdown needs of a server: an *asynq.Server.
type Stoppable interface {
	Stop()
	Shutdown()
}

// Shutdown stops every server taking new jobs first, then shuts them all
// down at once. Each gives the jobs it runs up to its ShutdownTimeout to
// finish and hands the rest back to the queue. One after another, a worker
// with a group took that timeout once per server, and kept taking new jobs
// on the servers still waiting their turn: a container stopped in between
// left those jobs to fail as "asynq: task lease expired".
func Shutdown(servers []Stoppable) {
	for _, server := range servers {
		server.Stop()
	}

	var wg sync.WaitGroup
	for _, server := range servers {
		wg.Go(server.Shutdown)
	}
	wg.Wait()
}

func (e *Redis) config(jobs map[string]job.Job, server Server) asynq.Config {
	return asynq.Config{
		Concurrency:       server.Concurrency,
		TaskCheckInterval: server.CheckInterval,
		Queues:            server.Queues,
		ShutdownTimeout:   e.Config.ShutdownTimeout,
		RetryDelayFunc: func(retries int, err error, task *asynq.Task) time.Duration {
			if release, ok := job.AsRelease(err); ok {
				return release.Delay
			}

			if job, ok := jobs[task.Type()].(job.JobWithBackoff); ok {
				return job.Backoff(retries + 1)
			}

			return asynq.DefaultRetryDelayFunc(retries, err, task)
		},
		IsFailure: func(err error) bool {
			if release, ok := job.AsRelease(err); ok && release.Silent {
				return false
			}

			if strings.Contains(err.Error(), "sorry, too many clients already") {
				return false
			}

			return true
		},
		ErrorHandler: FailureHandler(jobs),
	}
}

// FailureHandler is what a worker does when a task fails: a revoked task
// and a release are not failures, and a job is told of its failure and,
// once its retries are used up, that it failed. A task of a type no job is
// registered for is logged and left alone.
func FailureHandler(jobs map[string]job.Job) asynq.ErrorHandler {
	return asynq.ErrorHandlerFunc(func(ctx context.Context, task *asynq.Task, taskErr error) {
		// A revoked task is one the job or its debounce chose to drop.
		// asynq hands it here all the same, but it is not retried and did
		// not fail: on its last attempt it would otherwise be failed.
		if errors.Is(taskErr, asynq.RevokeTask) {
			return
		}

		retried, _ := asynq.GetRetryCount(ctx)
		maxRetry, _ := asynq.GetMaxRetry(ctx)

		// A release is the job asking to run later, not a fault. Only a
		// counted one that used up the last attempt goes on to fail.
		if release, ok := job.AsRelease(taskErr); ok && (release.Silent || retried < maxRetry) {
			log.Debug().Ctx(ctx).Str("task", task.Type()).Msgf("[queueing] Task %s released for %s", task.Type(), release.Delay)

			return
		}

		// What a job does about its failure is work of its own, outside the
		// span of the run that failed.
		ctx, finish := otel.Instance().StartJob(otel.Dispatched(ctx, task.Headers()), task.Type()+" failed")
		defer finish(nil)

		registered, ok := jobs[task.Type()]
		if !ok {
			// A task no job here is registered for (one renamed or removed
			// since it was queued): there is nothing to construct or tell.
			log.Error().Ctx(ctx).Err(taskErr).Str("task", task.Type()).Msgf("[queueing] Task %s failed and no job is registered for it", task.Type())

			return
		}

		constructed, err := registered.Construct(task.Payload())
		if err != nil {
			log.Error().Ctx(ctx).Err(err).Msgf("[queueing] Failed to construct job %s: %v", task.Type(), err)
			return
		}

		if jobWithHydration, ok := constructed.(job.JobWithHydration); ok {
			if err := jobWithHydration.Hydrate(ctx); err != nil {
				log.Error().Ctx(ctx).Err(err).Msgf("[queueing] Failed to hydrate job %s: %v", task.Type(), err)
				return
			}
		}

		if jobWithFailing, ok := constructed.(job.JobWithFailure); ok {
			jobWithFailing.Failure(ctx, taskErr)
		}

		if retried >= maxRetry {
			log.Error().Ctx(ctx).Err(taskErr).Msgf("[queueing] Task %s failed after %d retries, calling failed", task.Type(), retried)

			constructed.Failed(ctx, taskErr)
		} else {
			log.Warn().Ctx(ctx).Err(taskErr).Msgf("[queueing] Task %s failed on attempt %d/%d, will retry", task.Type(), retried, maxRetry)
		}
	})
}

type RedisClient struct {
	Connection string // a config.Redis connection name; default when empty
}

func (c RedisClient) MakeRedisClient() any {
	client, err := redisconnection.NewClient(c.Connection)
	if err != nil {
		panic(fmt.Errorf("[queueing] invalid Redis configuration: %w", err))
	}

	return client
}
