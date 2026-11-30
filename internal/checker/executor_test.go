package checker

import (
	"testing"
	"time"

	"github.com/oceanplexian/gogios/internal/objects"
)

func TestExecutorConcurrencyLimit(t *testing.T) {
	// Verify that no more than maxConcurrent checks run simultaneously.
	const concurrency = 4
	resultCh := make(chan *objects.CheckResult, 100)
	executor := NewExecutor(concurrency, resultCh)
	defer executor.Stop()

	// Submit checks that sleep briefly so we can observe concurrency
	for i := 0; i < 12; i++ {
		executor.Submit("host", "svc", "sleep 0.1", 5*time.Second, 0, 0, 0)
	}

	// Give checks time to start
	time.Sleep(50 * time.Millisecond)

	peak := executor.JobsRunning()
	if peak > int64(concurrency) {
		t.Errorf("JobsRunning()=%d exceeds concurrency limit %d", peak, concurrency)
	}

	// Drain results
	for i := 0; i < 12; i++ {
		select {
		case <-resultCh:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for result %d", i+1)
		}
	}
}

func TestExecutorDefaultConcurrency(t *testing.T) {
	resultCh := make(chan *objects.CheckResult, 1)
	executor := NewExecutor(0, resultCh)
	defer executor.Stop()
	// 0 should default to 256 workers
	if executor.Workers() != 256 {
		t.Errorf("expected default concurrency 256, got %d", executor.Workers())
	}
}

func TestExecutorWorkerPoolProcessesAllJobs(t *testing.T) {
	// Verify the worker pool actually completes all submitted jobs
	const numJobs = 50
	resultCh := make(chan *objects.CheckResult, numJobs)
	executor := NewExecutor(8, resultCh)

	defer executor.Stop()
	submitted, received := 0, 0
	deadline := time.After(10 * time.Second)
	for received < numJobs {
		for submitted < numJobs && executor.Submit("host", "svc", "/usr/bin/true", 5*time.Second, 0, 0, 0) {
			submitted++
		}
		select {
		case <-resultCh:
			received++
		case <-deadline:
			t.Fatalf("timed out: submitted %d, received %d/%d results", submitted, received, numJobs)
		}
	}
}

func TestExecutorOverflowDoesNotBlock(t *testing.T) {
	// No workers consume this queue, so the rejection is deterministic.
	executor := &Executor{jobCh: make(chan checkJob, 1)}
	submit := func() bool {
		return executor.Submit("host", "svc", "/usr/bin/true", time.Second, 0, 0, 0)
	}
	if !submit() {
		t.Fatal("empty queue rejected a job")
	}
	done := make(chan bool, 1)
	go func() { done <- submit() }()
	select {
	case accepted := <-done:
		if accepted {
			t.Fatal("full queue accepted a job")
		}
	case <-time.After(time.Second):
		t.Fatal("Submit blocked on a full queue")
	}
}
