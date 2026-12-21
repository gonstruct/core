package resolvers_test

import (
	"context"
	"errors"
	"testing"

	"github.com/gonstruct/core/queueing/job"
	"github.com/gonstruct/core/queueing/resolvers"
	"github.com/hibiken/asynq"
)

type failing struct {
	job.Queueable[*failing]

	failed *int
}

func (*failing) Name() string                 { return "failing" }
func (*failing) Handle(context.Context) error { return nil }
func (self *failing) Failed(context.Context, error) {
	if self.failed != nil {
		*self.failed++
	}
}

func TestFailureHandlerLeavesAnUnregisteredTaskAlone(t *testing.T) {
	handler := resolvers.FailureHandler(map[string]job.Job{"plain": new(plain)})

	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("a failed task no job is registered for panicked: %v", recovered)
		}
	}()
	handler.HandleError(context.Background(), asynq.NewTask("gone", []byte("{}")), errors.New("handler not found for task gone"))
}

func TestFailureHandlerStillFailsARegisteredJob(t *testing.T) {
	handler := resolvers.FailureHandler(map[string]job.Job{"failing": new(failing)})

	handler.HandleError(context.Background(), asynq.NewTask("failing", []byte("{}")), errors.New("boom"))
}

func TestRegisteredFailsAnUnregisteredTaskWithoutRetries(t *testing.T) {
	called := false
	handler := resolvers.Registered(asynq.HandlerFunc(func(context.Context, *asynq.Task) error {
		called = true

		return nil
	}), map[string]job.Job{"plain": new(plain)})

	err := handler.ProcessTask(context.Background(), asynq.NewTask("gone", nil))
	if !errors.Is(err, asynq.SkipRetry) {
		t.Fatalf("an unregistered task should skip its retries, got %v", err)
	}
	if called {
		t.Fatal("an unregistered task reached the handler")
	}

	if err := handler.ProcessTask(context.Background(), asynq.NewTask("plain", nil)); err != nil {
		t.Fatalf("a registered task should reach the handler, got %v", err)
	}
	if !called {
		t.Fatal("a registered task never reached the handler")
	}
}
