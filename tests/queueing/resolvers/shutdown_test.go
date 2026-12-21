package resolvers_test

import (
	"sync"
	"testing"
	"time"

	"github.com/gonstruct/core/queueing/resolvers"
)

// server records when it was stopped and shut down, and takes a while to
// shut down, as a server with a job still running does.
type server struct {
	mu       *sync.Mutex
	events   *[]string
	name     string
	draining time.Duration
}

func (self server) record(event string) {
	self.mu.Lock()
	defer self.mu.Unlock()
	*self.events = append(*self.events, event+" "+self.name)
}

func (self server) Stop() { self.record("stop") }
func (self server) Shutdown() {
	self.record("shutdown")
	time.Sleep(self.draining)
}

func TestShutdownStopsEveryServerBeforeShuttingAnyDown(t *testing.T) {
	var mu sync.Mutex
	events := []string{}
	servers := []resolvers.Stoppable{
		server{mu: &mu, events: &events, name: "ci"},
		server{mu: &mu, events: &events, name: "default"},
	}

	resolvers.Shutdown(servers)

	if len(events) != 4 {
		t.Fatalf("events = %v, want each server stopped and shut down", events)
	}
	for _, event := range events[:2] {
		if event != "stop ci" && event != "stop default" {
			t.Fatalf("events = %v, want both servers stopped before either shuts down", events)
		}
	}
}

func TestShutdownShutsTheServersDownAtOnce(t *testing.T) {
	var mu sync.Mutex
	events := []string{}
	draining := 200 * time.Millisecond
	servers := []resolvers.Stoppable{
		server{mu: &mu, events: &events, name: "ci", draining: draining},
		server{mu: &mu, events: &events, name: "default", draining: draining},
	}

	started := time.Now()
	resolvers.Shutdown(servers)

	if took := time.Since(started); took >= 2*draining {
		t.Fatalf("shutting down two servers took %v, want about one server's %v", took, draining)
	}
}
