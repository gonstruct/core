package config

import "time"

type queueDriver string

const (
	SynchronousQueueDriver queueDriver = "sync"
	RedisQueueDriver       queueDriver = "redis"
)

func (driver queueDriver) Values() []queueDriver {
	return []queueDriver{
		SynchronousQueueDriver,
		RedisQueueDriver,
	}
}

func (driver queueDriver) String() string {
	return string(driver)
}

type Queue struct {
	Driver queueDriver
	// Concurrency and CheckInterval are for the workers that run every job
	// outside a group.
	Concurrency   int
	CheckInterval time.Duration // 0 uses asynq's default of 1s
	// Groups gives each engine.Group its own workers, by group name.
	Groups map[string]QueueGroup
	// ShutdownTimeout is how long a stopping worker lets the jobs it runs
	// finish before it hands them back to the queue. 0 uses asynq's
	// default of 8s. Keep it under the time the worker is given to stop
	// (a container's stop grace period): a worker killed sooner leaves its
	// jobs to fail as "asynq: task lease expired".
	ShutdownTimeout time.Duration
	Connections     struct {
		Redis RedisQueueConnection
	}
}

type QueueGroup struct {
	Concurrency   int
	CheckInterval time.Duration // 0 uses asynq's default of 1s
}

type RedisQueueConnection struct {
	Driver     queueDriver
	Connection RedisConnectionType
}
