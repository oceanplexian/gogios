package scheduler

import (
	"container/heap"
	"log"
	"sync"
	"time"

	"github.com/oceanplexian/gogios/internal/objects"
)

// Scheduler is the main event loop that dispatches checks and processes results.
type Scheduler struct {
	cfg      *objects.Config
	queue    EventQueue
	queueMu  sync.Mutex
	pending  map[checkKey]*Event
	wakeCh   chan struct{}
	hosts    map[string]*objects.Host
	services map[string]map[string]*objects.Service // host -> svc desc -> *Service

	resultCh  chan *objects.CheckResult
	commandCh chan Command
	stopCh    chan struct{}

	// Callbacks set by the application
	OnRunServiceCheck       func(svc *objects.Service, options int) bool
	OnRunHostCheck          func(host *objects.Host, options int) bool
	OnStatusSave            func()
	OnRetentionSave         func()
	OnLogRotation           func()
	OnExpireDowntime        func()
	OnServiceFreshnessCheck func(now time.Time)
	OnHostFreshnessCheck    func(now time.Time)
	OnProcessResult         func(cr *objects.CheckResult)
	OnProcessResults        func(results []*objects.CheckResult) // batch version — preferred over OnProcessResult

	// Counters
	currentlyRunningServiceChecks int
	lastTimeChange                time.Time

	// Reusable batch buffer for result draining.
	resultBatch []*objects.CheckResult
}

type checkKey struct {
	kind          int
	forced        bool
	host, service string
}

func (e *Event) checkKey() checkKey {
	return checkKey{kind: e.Type, forced: e.CheckOptions&objects.CheckOptionForceExecution != 0, host: e.HostName, service: e.ServiceDescription}
}

// Command represents an external command sent to the scheduler.
type Command struct {
	Name string
	Args []string
}

// New creates a new Scheduler.
func New(cfg *objects.Config, hosts []*objects.Host, services []*objects.Service, resultCh chan *objects.CheckResult) *Scheduler {
	s := &Scheduler{
		cfg:         cfg,
		pending:     make(map[checkKey]*Event),
		wakeCh:      make(chan struct{}, 1),
		hosts:       make(map[string]*objects.Host, len(hosts)),
		services:    make(map[string]map[string]*objects.Service),
		resultCh:    resultCh,
		commandCh:   make(chan Command, 100),
		stopCh:      make(chan struct{}),
		resultBatch: make([]*objects.CheckResult, 0, maxResultBatch),
	}

	for _, h := range hosts {
		s.hosts[h.Name] = h
	}
	for _, svc := range services {
		if svc.Host == nil {
			continue
		}
		if s.services[svc.Host.Name] == nil {
			s.services[svc.Host.Name] = make(map[string]*objects.Service)
		}
		s.services[svc.Host.Name][svc.Description] = svc
	}

	return s
}

// Init schedules all initial checks and recurring events, then returns.
func (s *Scheduler) Init(hosts []*objects.Host, services []*objects.Service) {
	now := time.Now()

	// Schedule initial checks
	checkEvents, _ := InitTimingLoop(s.cfg, services, hosts, now)
	for _, e := range checkEvents {
		s.AddEvent(e)
	}

	// Schedule recurring system events
	recurring := RecurringEvents(now,
		s.cfg.CheckReaperInterval,
		s.cfg.OrphanCheckInterval,
		s.cfg.ServiceFreshnessCheckInterval,
		s.cfg.HostFreshnessCheckInterval,
		s.cfg.StatusUpdateInterval,
		s.cfg.RetentionUpdateInterval,
		s.cfg.AutoReschedulingInterval,
		s.cfg.CheckServiceFreshness,
		s.cfg.CheckHostFreshness,
		s.cfg.AutoReschedulingEnabled,
	)
	for _, e := range recurring {
		s.AddEvent(e)
	}
}

// SendCommand sends an external command to the scheduler.
func (s *Scheduler) SendCommand(cmd Command) {
	s.commandCh <- cmd
}

// Stop signals the scheduler to shut down. Safe to call multiple times.
func (s *Scheduler) Stop() {
	select {
	case <-s.stopCh:
		// Already closed
	default:
		close(s.stopCh)
	}
}

// Run is the main event loop. It blocks until Stop() is called.
func (s *Scheduler) Run() {
	s.lastTimeChange = time.Now()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	for {
		timer.Reset(s.nextWait())
		select {
		case <-s.stopCh:
			return

		case cr := <-s.resultCh:
			// Limit each batch so passive input cannot starve due events.
			s.resultBatch = append(s.resultBatch[:0], cr)
			for len(s.resultBatch) < maxResultBatch {
				select {
				case cr2 := <-s.resultCh:
					s.resultBatch = append(s.resultBatch, cr2)
				default:
					goto drained
				}
			}
		drained:
			s.processResultBatch(s.resultBatch)

		case cmd := <-s.commandCh:
			s.handleCommand(cmd)

		case <-s.wakeCh:
			// A newly queued command may have moved the next deadline.

		case <-timer.C:
			s.fireReadyEvents()
		}
	}
}

const maxResultBatch = 1024

// processResultBatch dispatches a batch of results using the batch callback
// if available, otherwise falls back to individual processing.
func (s *Scheduler) processResultBatch(batch []*objects.CheckResult) {
	defer clear(batch)
	if s.OnProcessResults != nil {
		s.OnProcessResults(batch)
		return
	}
	if s.OnProcessResult != nil {
		for _, cr := range batch {
			s.OnProcessResult(cr)
		}
	}
}

// drainResults non-blocking drains all pending results from resultCh and
// processes them. Called from within fireReadyEvents to keep workers flowing
// during long dispatch bursts.
func (s *Scheduler) drainResults() {
	s.resultBatch = s.resultBatch[:0]
	for len(s.resultBatch) < maxResultBatch {
		select {
		case cr := <-s.resultCh:
			s.resultBatch = append(s.resultBatch, cr)
		default:
			s.processResultBatch(s.resultBatch)
			return
		}
	}
	s.processResultBatch(s.resultBatch)
}

// drainInterval controls how often fireReadyEvents pauses to drain pending
// check results. Lower values keep workers flowing at the cost of more
// drain overhead; higher values improve dispatch throughput but risk
// filling the result channel buffer.
const drainInterval = 2048

// fireReadyEvents fires events whose RunTime has arrived (within 100ms tolerance).
// Every drainInterval events, it pauses to process pending results so that
// workers don't stall waiting for resultCh buffer space during large bursts.
func (s *Scheduler) fireReadyEvents() {
	now := time.Now()
	tolerance := 100 * time.Millisecond

	// Detect time change
	elapsed := now.Sub(s.lastTimeChange)
	if elapsed < -30*time.Second || elapsed > 5*time.Minute {
		log.Printf("Time change detected (%.1fs drift), adjusting events", elapsed.Seconds())
		s.compensateTimeChange(now)
	}
	s.lastTimeChange = now

	dispatched := 0
	for next := s.popReady(now.Add(tolerance)); next != nil; next = s.popReady(now.Add(tolerance)) {
		dispatched++
		if dispatched%drainInterval == 0 {
			s.drainResults()
		}

		if !s.shouldRunEvent(next) {
			continue
		}
		if s.isExecuting(next) {
			if next.CheckOptions&objects.CheckOptionForceExecution != 0 {
				next.RunTime = now.Add(NudgeDuration())
				s.AddEvent(next)
			}
			continue
		}
		if !s.handleEvent(next, now) {
			next.RunTime = now.Add(NudgeDuration())
			s.AddEvent(next)
			continue
		}

		if next.Recurring && next.Interval > 0 {
			next.RunTime = next.RunTime.Add(next.Interval)
			if next.RunTime.Before(now) {
				next.RunTime = now.Add(next.Interval)
			}
			s.AddEvent(next)
		}
	}

	// Final drain after all events dispatched.
	if dispatched > drainInterval {
		s.drainResults()
	}
}

// isExecuting reports whether the entity already has a check in flight.
func (s *Scheduler) isExecuting(e *Event) bool {
	switch e.Type {
	case EventServiceCheck:
		if svcMap := s.services[e.HostName]; svcMap != nil {
			if svc := svcMap[e.ServiceDescription]; svc != nil {
				return svc.IsExecuting
			}
		}
	case EventHostCheck:
		if host := s.hosts[e.HostName]; host != nil {
			return host.IsExecuting
		}
	}
	return false
}

// shouldRunEvent discards checks for disabled objects. A globally paused
// scheduler keeps its pending events until the corresponding checks resume.
func (s *Scheduler) shouldRunEvent(e *Event) bool {
	forced := e.CheckOptions&objects.CheckOptionForceExecution != 0

	switch e.Type {
	case EventServiceCheck:
		if forced {
			return true
		}
		svc := s.services[e.HostName][e.ServiceDescription]
		return svc != nil && svc.ActiveChecksEnabled && svc.CheckInterval > 0

	case EventHostCheck:
		if forced {
			return true
		}
		host := s.hosts[e.HostName]
		return host != nil && host.ActiveChecksEnabled && host.CheckInterval > 0

	default:
		return true
	}
}

// handleEvent returns false when a due check must be retried after backpressure.
func (s *Scheduler) handleEvent(e *Event, now time.Time) bool {
	forced := e.CheckOptions&objects.CheckOptionForceExecution != 0
	switch e.Type {
	case EventServiceCheck:
		svc := s.services[e.HostName][e.ServiceDescription]
		if svc == nil || s.OnRunServiceCheck == nil {
			return true
		}
		if !forced && !s.cfg.ExecuteServiceChecks {
			return false
		}
		if s.cfg.MaxParallelServiceChecks > 0 &&
			s.currentlyRunningServiceChecks >= s.cfg.MaxParallelServiceChecks {
			return false
		}
		svc.Latency = max(0, now.Sub(e.RunTime).Seconds())
		if !s.OnRunServiceCheck(svc, e.CheckOptions) {
			return false
		}
		svc.NextCheck = e.RunTime
		svc.IsExecuting = true
		s.currentlyRunningServiceChecks++

	case EventHostCheck:
		host := s.hosts[e.HostName]
		if host == nil || s.OnRunHostCheck == nil {
			return true
		}
		if !forced && !s.cfg.ExecuteHostChecks {
			return false
		}
		host.Latency = max(0, now.Sub(e.RunTime).Seconds())
		if !s.OnRunHostCheck(host, e.CheckOptions) {
			return false
		}
		host.NextCheck = e.RunTime
		host.IsExecuting = true

	case EventStatusSave:
		if s.OnStatusSave != nil {
			s.OnStatusSave()
		}

	case EventRetentionSave:
		if s.OnRetentionSave != nil {
			s.OnRetentionSave()
		}

	case EventLogRotation:
		if s.OnLogRotation != nil {
			s.OnLogRotation()
		}

	case EventSFreshnessCheck:
		if s.OnServiceFreshnessCheck != nil {
			s.OnServiceFreshnessCheck(now)
		}

	case EventHFreshnessCheck:
		if s.OnHostFreshnessCheck != nil {
			s.OnHostFreshnessCheck(now)
		}

	case EventOrphanCheck:
		s.checkOrphans(now)

	case EventExpireDowntime:
		if s.OnExpireDowntime != nil {
			s.OnExpireDowntime()
		}

	case EventCheckReaper:
		// In Go, results come via channel, so this is mostly a no-op.
		// Could be used to check for external check result files.
	}
	return true
}

func (s *Scheduler) handleCommand(cmd Command) {
	// External command dispatch - placeholder for task #8
	_ = cmd
}

// checkOrphans finds checks that have been executing too long and reschedules them.
// It also sweeps for "limbo" services/hosts — entities that ShouldBeScheduled and have
// ActiveChecksEnabled but are not currently executing and whose NextCheck is well in the
// past. This backstops the case where a check event got lost from the heap (e.g. after
// a wedged state, time-change compensation gone wrong, or any future bug we haven't
// found yet). The worst case here is a single duplicate event, which is harmless.
func (s *Scheduler) checkOrphans(now time.Time) {
	svcTimeout := time.Duration(s.cfg.ServiceCheckTimeout) * time.Second
	hostTimeout := time.Duration(s.cfg.HostCheckTimeout) * time.Second
	reaperSlack := time.Duration(s.cfg.CheckReaperInterval)*time.Second + 10*time.Minute

	il := s.cfg.IntervalLength
	if il <= 0 {
		il = 60
	}

	for _, svcMap := range s.services {
		for _, svc := range svcMap {
			if svc.IsExecuting {
				expected := svc.NextCheck.Add(time.Duration(svc.Latency*float64(time.Second)) + svcTimeout + reaperSlack)
				if expected.Before(now) {
					svc.IsExecuting = false
					s.DecrementRunningServiceChecks()
					svc.NextCheck = now
					s.AddEvent(&Event{
						Type:               EventServiceCheck,
						RunTime:            now,
						HostName:           svc.Host.Name,
						ServiceDescription: svc.Description,
						CheckOptions:       objects.CheckOptionOrphanCheck,
					})
				}
				continue
			}

			// Limbo backstop: service should be actively scheduled but has no
			// pending event firing it. Re-queue if NextCheck is way in the past.
			if !svc.ShouldBeScheduled || !svc.ActiveChecksEnabled {
				continue
			}
			if svc.CheckInterval <= 0 {
				continue
			}
			intervalSecs := svc.CheckInterval * float64(il)
			limboThreshold := now.Add(-time.Duration(2 * intervalSecs * float64(time.Second)))
			if svc.NextCheck.IsZero() || svc.NextCheck.Before(limboThreshold) {
				log.Printf("Limbo service detected: %s/%s next_check=%v — re-queuing",
					svc.Host.Name, svc.Description, svc.NextCheck)
				svc.NextCheck = now
				s.AddEvent(&Event{
					Type:               EventServiceCheck,
					RunTime:            now,
					HostName:           svc.Host.Name,
					ServiceDescription: svc.Description,
					CheckOptions:       objects.CheckOptionOrphanCheck,
				})
			}
		}
	}

	for _, host := range s.hosts {
		if host.IsExecuting {
			expected := host.NextCheck.Add(time.Duration(host.Latency*float64(time.Second)) + hostTimeout + reaperSlack)
			if expected.Before(now) {
				host.IsExecuting = false
				host.NextCheck = now
				s.AddEvent(&Event{
					Type:         EventHostCheck,
					RunTime:      now,
					HostName:     host.Name,
					CheckOptions: objects.CheckOptionOrphanCheck,
				})
			}
			continue
		}

		// Limbo backstop for hosts — same logic as services above.
		if !host.ShouldBeScheduled || !host.ActiveChecksEnabled {
			continue
		}
		if host.CheckInterval <= 0 {
			continue
		}
		intervalSecs := host.CheckInterval * float64(il)
		limboThreshold := now.Add(-time.Duration(2 * intervalSecs * float64(time.Second)))
		if host.NextCheck.IsZero() || host.NextCheck.Before(limboThreshold) {
			log.Printf("Limbo host detected: %s next_check=%v — re-queuing",
				host.Name, host.NextCheck)
			host.NextCheck = now
			s.AddEvent(&Event{
				Type:         EventHostCheck,
				RunTime:      now,
				HostName:     host.Name,
				CheckOptions: objects.CheckOptionOrphanCheck,
			})
		}
	}
}

// compensateTimeChange adjusts all events when a system time change is detected.
func (s *Scheduler) compensateTimeChange(now time.Time) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	for _, e := range s.queue {
		if e.RunTime.After(now.Add(5 * time.Minute)) {
			// Event is too far in the future, bring it back
			e.RunTime = now.Add(NudgeDuration())
		}
	}
	heap.Init(&s.queue)
}

// RegisterHost adds a host to the scheduler's internal lookup map so it
// can be resolved when host check events fire. Use this for dynamically
// created hosts after the scheduler has been initialized.
func (s *Scheduler) RegisterHost(h *objects.Host) {
	s.hosts[h.Name] = h
}

// RegisterService adds a service to the scheduler's lookup map so a forced
// freshness check can execute for services dynamically created after Init.
func (s *Scheduler) RegisterService(svc *objects.Service) {
	if svc == nil || svc.Host == nil {
		return
	}
	if s.services[svc.Host.Name] == nil {
		s.services[svc.Host.Name] = make(map[string]*objects.Service)
	}
	s.services[svc.Host.Name][svc.Description] = svc
}

// AddEvent keeps the earliest regular check and the earliest forced check
// for each object.
func (s *Scheduler) AddEvent(e *Event) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if e.Type == EventHostCheck || e.Type == EventServiceCheck {
		key := e.checkKey()
		if previous := s.pending[key]; previous != nil {
			if !e.RunTime.Before(previous.RunTime) {
				return
			}
			heap.Remove(&s.queue, previous.index)
		}
		s.pending[key] = e
	}
	heap.Push(&s.queue, e)
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Scheduler) nextWait() time.Duration {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.queue.Len() == 0 {
		return time.Second
	}
	return max(0, time.Until(s.queue[0].RunTime))
}

func (s *Scheduler) popReady(cutoff time.Time) *Event {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.queue.Len() == 0 || s.queue[0].RunTime.After(cutoff) {
		return nil
	}
	e := heap.Pop(&s.queue).(*Event)
	delete(s.pending, e.checkKey())
	return e
}

// QueueLen returns the number of events in the queue.
func (s *Scheduler) QueueLen() int {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return s.queue.Len()
}

// DecrementRunningServiceChecks decrements the counter (called after result processing).
func (s *Scheduler) DecrementRunningServiceChecks() {
	if s.currentlyRunningServiceChecks > 0 {
		s.currentlyRunningServiceChecks--
	}
}
