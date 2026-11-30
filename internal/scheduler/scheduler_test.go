package scheduler

import (
	"container/heap"
	"testing"
	"time"

	"github.com/oceanplexian/gogios/internal/objects"
)

func TestEventQueue_Ordering(t *testing.T) {
	eq := &EventQueue{}
	heap.Init(eq)

	now := time.Now()
	heap.Push(eq, &Event{Type: EventServiceCheck, RunTime: now.Add(3 * time.Second)})
	heap.Push(eq, &Event{Type: EventHostCheck, RunTime: now.Add(1 * time.Second)})
	heap.Push(eq, &Event{Type: EventStatusSave, RunTime: now.Add(2 * time.Second)})

	e1 := heap.Pop(eq).(*Event)
	if e1.Type != EventHostCheck {
		t.Errorf("expected host check first, got type %d", e1.Type)
	}
	e2 := heap.Pop(eq).(*Event)
	if e2.Type != EventStatusSave {
		t.Errorf("expected status save second, got type %d", e2.Type)
	}
	e3 := heap.Pop(eq).(*Event)
	if e3.Type != EventServiceCheck {
		t.Errorf("expected service check third, got type %d", e3.Type)
	}
}

func TestEventQueue_PriorityAtSameTime(t *testing.T) {
	eq := &EventQueue{}
	heap.Init(eq)

	now := time.Now()
	heap.Push(eq, &Event{Type: EventServiceCheck, RunTime: now, Priority: 0})
	heap.Push(eq, &Event{Type: EventHostCheck, RunTime: now, Priority: 1})

	e := heap.Pop(eq).(*Event)
	if e.Type != EventHostCheck {
		t.Error("higher priority should fire first at same time")
	}
}

func TestInitTimingLoop_SpreadChecks(t *testing.T) {
	cfg := objects.DefaultConfig()
	cfg.ServiceInterCheckDelayMethod = ICDSmart
	cfg.HostInterCheckDelayMethod = ICDSmart

	host := &objects.Host{
		Name:                "h1",
		CheckInterval:       5,
		ActiveChecksEnabled: true,
		MaxCheckAttempts:    3,
	}
	svcs := make([]*objects.Service, 10)
	for i := range svcs {
		svcs[i] = &objects.Service{
			Host:                host,
			Description:         "svc" + string(rune('0'+i)),
			CheckInterval:       5,
			RetryInterval:       1,
			ActiveChecksEnabled: true,
			MaxCheckAttempts:    3,
		}
	}

	now := time.Now()
	events, params := InitTimingLoop(cfg, svcs, []*objects.Host{host}, now)

	if params.TotalScheduledSvcs != 10 {
		t.Errorf("expected 10 scheduled svcs, got %d", params.TotalScheduledSvcs)
	}
	if params.TotalScheduledHosts != 1 {
		t.Errorf("expected 1 scheduled host, got %d", params.TotalScheduledHosts)
	}
	if len(events) != 11 { // 10 svcs + 1 host
		t.Errorf("expected 11 events, got %d", len(events))
	}

	// All events should be scheduled after now
	for i, e := range events {
		if e.RunTime.Before(now) {
			t.Errorf("event %d scheduled before now", i)
		}
	}

	// Check that not all service checks fire at the same time
	firstSvc := events[0].RunTime
	allSame := true
	for _, e := range events[:10] {
		if !e.RunTime.Equal(firstSvc) {
			allSame = false
			break
		}
	}
	if allSame && params.ServiceICD > 0 {
		t.Error("service checks should be spread over time")
	}
}

func TestScheduleServiceCheck_Deconfliction(t *testing.T) {
	now := time.Now()
	earlier := now.Add(-time.Second)
	later := now.Add(time.Second)

	// New forced replaces existing non-forced
	existing := &Event{RunTime: earlier, CheckOptions: 0}
	e, replace := ScheduleServiceCheck(existing, later, objects.CheckOptionForceExecution)
	if !replace {
		t.Error("forced should replace non-forced")
	}
	if e == nil {
		t.Fatal("expected new event")
	}

	// Existing forced keeps over new non-forced
	existing = &Event{RunTime: later, CheckOptions: objects.CheckOptionForceExecution}
	_, replace = ScheduleServiceCheck(existing, earlier, 0)
	if replace {
		t.Error("non-forced should not replace forced")
	}

	// Both non-forced: earlier wins
	existing = &Event{RunTime: later, CheckOptions: 0}
	e, replace = ScheduleServiceCheck(existing, earlier, 0)
	if !replace {
		t.Error("earlier non-forced should replace later")
	}
	if e == nil {
		t.Fatal("expected new event")
	}
}

func TestCheckOrphans_LimboServiceReQueued(t *testing.T) {
	cfg := objects.DefaultConfig()

	host := &objects.Host{
		Name:                "limbo-host",
		CheckInterval:       5,
		ActiveChecksEnabled: true,
		ShouldBeScheduled:   true,
	}
	svc := &objects.Service{
		Host:                host,
		Description:         "limbo-svc",
		CheckInterval:       5, // 5 * IntervalLength(60) = 300s; limbo threshold = 600s
		ActiveChecksEnabled: true,
		ShouldBeScheduled:   true,
		IsExecuting:         false,
		NextCheck:           time.Now().Add(-2 * time.Hour),
	}

	s := New(cfg, []*objects.Host{host}, []*objects.Service{svc}, make(chan *objects.CheckResult, 1))
	heap.Init(&s.queue)

	now := time.Now()
	s.checkOrphans(now)

	// Find a service-check event for the limbo service.
	var found *Event
	for _, e := range s.queue {
		if e.Type == EventServiceCheck &&
			e.HostName == "limbo-host" &&
			e.ServiceDescription == "limbo-svc" {
			found = e
			break
		}
	}
	if found == nil {
		t.Fatalf("expected EventServiceCheck for limbo service to be pushed, queue has %d events", s.queue.Len())
	}
	if found.CheckOptions&objects.CheckOptionOrphanCheck == 0 {
		t.Errorf("expected re-queued event to have CheckOptionOrphanCheck, got %d", found.CheckOptions)
	}
	if found.RunTime.After(now.Add(time.Second)) {
		t.Errorf("expected RunTime ~= now, got %v (now=%v)", found.RunTime, now)
	}
	if !svc.NextCheck.Equal(found.RunTime) && svc.NextCheck.Before(now) {
		t.Errorf("expected svc.NextCheck to be advanced to now, got %v", svc.NextCheck)
	}
}

func TestCheckOrphans_LimboHostReQueued(t *testing.T) {
	cfg := objects.DefaultConfig()

	host := &objects.Host{
		Name:                "limbo-host",
		CheckInterval:       5,
		ActiveChecksEnabled: true,
		ShouldBeScheduled:   true,
		IsExecuting:         false,
		NextCheck:           time.Now().Add(-2 * time.Hour),
	}

	s := New(cfg, []*objects.Host{host}, nil, make(chan *objects.CheckResult, 1))
	heap.Init(&s.queue)

	now := time.Now()
	s.checkOrphans(now)

	var found *Event
	for _, e := range s.queue {
		if e.Type == EventHostCheck && e.HostName == "limbo-host" {
			found = e
			break
		}
	}
	if found == nil {
		t.Fatalf("expected EventHostCheck for limbo host to be pushed, queue has %d events", s.queue.Len())
	}
	if found.CheckOptions&objects.CheckOptionOrphanCheck == 0 {
		t.Errorf("expected re-queued event to have CheckOptionOrphanCheck, got %d", found.CheckOptions)
	}
}

func TestCheckOrphans_HealthyServiceNotReQueued(t *testing.T) {
	cfg := objects.DefaultConfig()

	host := &objects.Host{Name: "h1", CheckInterval: 5, ActiveChecksEnabled: true, ShouldBeScheduled: true}
	svc := &objects.Service{
		Host:                host,
		Description:         "healthy",
		CheckInterval:       5,
		ActiveChecksEnabled: true,
		ShouldBeScheduled:   true,
		IsExecuting:         false,
		NextCheck:           time.Now().Add(30 * time.Second),
	}

	s := New(cfg, []*objects.Host{host}, []*objects.Service{svc}, make(chan *objects.CheckResult, 1))
	heap.Init(&s.queue)

	s.checkOrphans(time.Now())

	for _, e := range s.queue {
		if e.Type == EventServiceCheck && e.ServiceDescription == "healthy" {
			t.Errorf("healthy service should not be re-queued by checkOrphans")
		}
	}
}

func TestCheckOrphans_DisabledServiceNotReQueued(t *testing.T) {
	cfg := objects.DefaultConfig()

	host := &objects.Host{Name: "h1", CheckInterval: 5, ActiveChecksEnabled: true, ShouldBeScheduled: true}
	// Stale NextCheck but checks are disabled — should not re-queue.
	svc := &objects.Service{
		Host:                host,
		Description:         "disabled",
		CheckInterval:       5,
		ActiveChecksEnabled: false,
		ShouldBeScheduled:   true,
		IsExecuting:         false,
		NextCheck:           time.Now().Add(-2 * time.Hour),
	}

	s := New(cfg, []*objects.Host{host}, []*objects.Service{svc}, make(chan *objects.CheckResult, 1))
	heap.Init(&s.queue)

	s.checkOrphans(time.Now())

	for _, e := range s.queue {
		if e.Type == EventServiceCheck && e.ServiceDescription == "disabled" {
			t.Errorf("service with ActiveChecksEnabled=false should not be re-queued")
		}
	}
}

// dueServiceCheck builds a scheduler with one service and a single due
// service-check event for it, ready to drive through fireReadyEvents.
func dueServiceCheckScheduler(t *testing.T, isExecuting bool, opts int) (*Scheduler, *objects.Service, *int) {
	t.Helper()
	cfg := objects.DefaultConfig()
	cfg.ExecuteServiceChecks = true

	host := &objects.Host{Name: "h1", ActiveChecksEnabled: true, ShouldBeScheduled: true}
	svc := &objects.Service{
		Host:                host,
		Description:         "SSH",
		CheckInterval:       5,
		ActiveChecksEnabled: true,
		ShouldBeScheduled:   true,
		IsExecuting:         isExecuting,
	}
	s := New(cfg, []*objects.Host{host}, []*objects.Service{svc}, make(chan *objects.CheckResult, 1))
	heap.Init(&s.queue)

	runs := 0
	s.OnRunServiceCheck = func(_ *objects.Service, _ int) bool {
		runs++
		return true
	}

	now := time.Now()
	s.lastTimeChange = now // avoid the time-change compensation branch
	heap.Push(&s.queue, &Event{
		Type:               EventServiceCheck,
		RunTime:            now.Add(-time.Millisecond),
		HostName:           "h1",
		ServiceDescription: "SSH",
		CheckOptions:       opts,
	})
	return s, svc, &runs
}

// A service whose previous check is still in flight must NOT be dispatched
// again, and the redundant event must be dropped (not nudged). This is the
// guard that prevents runaway concurrent-check storms against slow targets.
func TestFireReadyEvents_SkipsServiceAlreadyExecuting(t *testing.T) {
	s, _, runs := dueServiceCheckScheduler(t, true /*isExecuting*/, 0)

	s.fireReadyEvents()

	if *runs != 0 {
		t.Errorf("expected 0 dispatches for an already-executing service, got %d", *runs)
	}
	for _, e := range s.queue {
		if e.Type == EventServiceCheck && e.ServiceDescription == "SSH" {
			t.Errorf("redundant check event should be dropped while the service is executing, found one at %v", e.RunTime)
		}
	}
}

// The guard must not break normal operation: a service that is not executing
// dispatches exactly once and is marked executing.
func TestFireReadyEvents_RunsServiceNotExecuting(t *testing.T) {
	s, svc, runs := dueServiceCheckScheduler(t, false /*isExecuting*/, 0)

	s.fireReadyEvents()

	if *runs != 1 {
		t.Errorf("expected 1 dispatch for an idle service, got %d", *runs)
	}
	if !svc.IsExecuting {
		t.Errorf("service should be marked IsExecuting after dispatch")
	}
}

// Keep a forced check pending while another check is executing.
func TestFireReadyEvents_ForcedWaitsForExecution(t *testing.T) {
	s, _, runs := dueServiceCheckScheduler(t, true /*isExecuting*/, objects.CheckOptionForceExecution)

	s.fireReadyEvents()

	if *runs != 0 || s.QueueLen() != 1 {
		t.Fatalf("forced check was not deferred: ran %d, queued %d", *runs, s.QueueLen())
	}
}

func TestRecurringEvents(t *testing.T) {
	now := time.Now()
	events := RecurringEvents(now, 10, 60, 60, 60, 60, 60, 30, true, true, false)
	// Should have: reaper, orphan, sfreshness, hfreshness, status, retention,
	// expire_downtime. NOT auto_reschedule (disabled).
	if len(events) != 7 {
		t.Errorf("expected 7 recurring events, got %d", len(events))
	}
	for _, e := range events {
		if !e.Recurring {
			t.Errorf("event type %d should be recurring", e.Type)
		}
	}
}

func TestFreshnessEventsInvokeTheirCallbacks(t *testing.T) {
	s := New(objects.DefaultConfig(), nil, nil, make(chan *objects.CheckResult, 1))
	serviceCalls := 0
	hostCalls := 0
	s.OnServiceFreshnessCheck = func(time.Time) { serviceCalls++ }
	s.OnHostFreshnessCheck = func(time.Time) { hostCalls++ }
	now := time.Now()

	s.handleEvent(&Event{Type: EventSFreshnessCheck}, now)
	s.handleEvent(&Event{Type: EventHFreshnessCheck}, now)

	if serviceCalls != 1 || hostCalls != 1 {
		t.Fatalf("freshness callbacks = service:%d host:%d, want 1 each",
			serviceCalls, hostCalls)
	}
}

func TestRegisterServiceMakesDynamicServiceDispatchable(t *testing.T) {
	cfg := objects.DefaultConfig()
	host := &objects.Host{Name: "dynamic"}
	s := New(cfg, []*objects.Host{host}, nil, make(chan *objects.CheckResult, 1))
	svc := &objects.Service{
		Host:                host,
		Description:         "nrdc",
		ActiveChecksEnabled: false,
	}
	s.RegisterService(svc)
	called := false
	s.OnRunServiceCheck = func(got *objects.Service, options int) bool {
		called = got == svc && options&objects.CheckOptionFreshnessCheck != 0
		return true
	}
	s.handleEvent(&Event{
		Type:               EventServiceCheck,
		HostName:           host.Name,
		ServiceDescription: svc.Description,
		CheckOptions: objects.CheckOptionForceExecution |
			objects.CheckOptionFreshnessCheck,
	}, time.Now())
	if !called {
		t.Fatal("registered dynamic service did not dispatch forced freshness check")
	}
}

func TestDisabledServiceEventsDoNotAccumulate(t *testing.T) {
	s, svc, runs := dueServiceCheckScheduler(t, false, 0)
	svc.ActiveChecksEnabled = false
	s.fireReadyEvents()
	for range 1000 {
		s.AddEvent(&Event{
			Type: EventServiceCheck, RunTime: time.Now(),
			HostName: svc.Host.Name, ServiceDescription: svc.Description,
		})
	}
	if n := s.QueueLen(); n != 1 {
		t.Fatalf("got %d queued events, want one per object", n)
	}
	s.fireReadyEvents()
	if *runs != 0 || s.QueueLen() != 0 {
		t.Fatalf("disabled service ran %d times and left %d events", *runs, s.QueueLen())
	}
}

func TestDispatchBackpressureReschedules(t *testing.T) {
	s, svc, _ := dueServiceCheckScheduler(t, false, 0)
	s.OnRunServiceCheck = func(*objects.Service, int) bool { return false }
	s.fireReadyEvents()
	if svc.IsExecuting || s.currentlyRunningServiceChecks != 0 || s.QueueLen() != 1 {
		t.Fatal("a rejected job must stay queued without claiming an execution slot")
	}
}
