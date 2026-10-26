// Package sched runs periodic background jobs without blocking request
// handling (FR-7). Jobs never overlap with themselves.
package sched

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// Job is one periodic task.
type Job struct {
	Name     string
	Interval time.Duration
	Run      func(ctx context.Context) error

	// RunOnStart triggers the job immediately when the scheduler starts.
	RunOnStart bool

	// Quiet suppresses the success log line. High-frequency housekeeping jobs
	// (the client-key file check runs every second) would otherwise write tens
	// of thousands of uninformative lines a day and bury real events. Failures
	// are always logged.
	Quiet bool
}

// Run records the outcome of one execution (FR-7.4).
type Run struct {
	Job       string        `json:"job"`
	StartedAt time.Time     `json:"started_at"`
	EndedAt   time.Time     `json:"ended_at"`
	Duration  time.Duration `json:"duration"`
	Err       string        `json:"error,omitempty"`
	Summary   string        `json:"summary,omitempty"`
}

// Scheduler owns a goroutine per job. It implements FR-7.3 (manual trigger),
// FR-7.4 (run history) and FR-7.7 (never blocks the request path).
type Scheduler struct {
	mu      sync.Mutex
	jobs    map[string]Job
	running map[string]bool
	history []Run
	histCap int
	log     *slog.Logger

	// store, when set, receives the runs worth persisting (see persistable).
	// Guarded by mu so a late Attach cannot race a job already executing.
	store *HistoryStore

	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// New returns a Scheduler keeping the last histCap runs per scheduler.
func New(log *slog.Logger, histCap int) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	if histCap <= 0 {
		histCap = 100
	}
	return &Scheduler{
		jobs:    make(map[string]Job),
		running: make(map[string]bool),
		histCap: histCap,
		log:     log,
	}
}

// Add registers a job. Adding a duplicate name replaces the previous job.
func (s *Scheduler) Add(j Job) error {
	if j.Name == "" {
		return fmt.Errorf("sched: job name is required")
	}
	if j.Run == nil {
		return fmt.Errorf("sched: job %q has no Run function", j.Name)
	}
	if j.Interval <= 0 {
		return fmt.Errorf("sched: job %q needs a positive interval", j.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[j.Name] = j
	return nil
}

// AttachHistory makes the scheduler persist the runs worth keeping, so run
// history survives a restart (FR-7.6, FR-13.5).
//
// It is separate from New so a scheduler that only wants in-memory history — the
// tests, and any caller that does not want a file written — keeps working.
func (s *Scheduler) AttachHistory(h *HistoryStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store = h
}

// HistoryStore returns the attached store, or nil.
func (s *Scheduler) HistoryStore() *HistoryStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

// Jobs returns the registered jobs.
func (s *Scheduler) Jobs() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, j)
	}
	return out
}

// Start launches one goroutine per job and returns immediately.
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return fmt.Errorf("sched: already started")
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	jobs := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, j)
	}
	s.mu.Unlock()

	for _, j := range jobs {
		s.wg.Add(1)
		go s.loop(ctx, j)
	}
	s.log.Info("scheduler started", "jobs", len(jobs))
	return nil
}

// Stop cancels every job and waits for them to return.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	s.log.Info("scheduler stopped")
}

// Trigger runs a job immediately, out of band (FR-7.3).
func (s *Scheduler) Trigger(name string) (Run, error) {
	s.mu.Lock()
	job, ok := s.jobs[name]
	s.mu.Unlock()
	if !ok {
		return Run{}, fmt.Errorf("sched: unknown job %q", name)
	}
	return s.execute(context.Background(), job), nil
}

// History returns the most recent runs, newest first.
func (s *Scheduler) History() []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Run, len(s.history))
	copy(out, s.history)
	return out
}

func (s *Scheduler) loop(ctx context.Context, j Job) {
	defer s.wg.Done()

	if j.RunOnStart {
		s.execute(ctx, j)
	}
	ticker := time.NewTicker(j.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.execute(ctx, j)
		}
	}
}

// execute runs one job unless the same job is already in flight (FR-7.3).
func (s *Scheduler) execute(ctx context.Context, j Job) Run {
	s.mu.Lock()
	if s.running[j.Name] {
		s.mu.Unlock()
		s.log.Warn("job already running, skipping", "job", j.Name)
		return Run{Job: j.Name, Err: "already running"}
	}
	s.running[j.Name] = true
	s.mu.Unlock()

	run := Run{Job: j.Name, StartedAt: time.Now()}
	err := j.Run(ctx)
	run.EndedAt = time.Now()
	run.Duration = run.EndedAt.Sub(run.StartedAt)
	if err != nil {
		run.Err = err.Error()
		s.log.Error("job failed", "job", j.Name, "duration", run.Duration, "err", err)
	} else if !j.Quiet {
		s.log.Info("job finished", "job", j.Name, "duration", run.Duration)
	}

	s.mu.Lock()
	s.running[j.Name] = false
	s.history = append([]Run{run}, s.history...)
	if len(s.history) > s.histCap {
		s.history = s.history[:s.histCap]
	}
	store := s.store
	s.mu.Unlock()

	// Persisted outside the lock, and a failure to write must not turn a
	// successful job into a failed one: the run already happened, and the
	// in-memory history already has it.
	if store != nil && persistable(j, run) {
		if err := store.Record(run); err != nil {
			s.log.Warn("could not persist the job run", "job", j.Name, "err", err)
		}
	}
	return run
}

// WarmHistory seeds the in-memory history from persisted runs, newest first, so a
// restart does not erase the record of what the jobs were doing before it.
//
// Only entries newer than the oldest one already held are added: a warm-up racing
// live jobs must not replace a current record with an older one. The return value
// is how many restored runs are actually *retained* after the cap is applied, not
// how many were appended — a caller logging this number would otherwise claim to
// have restored a hundred records into a fifty-entry history.
func (s *Scheduler) WarmHistory(runs []Run) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest time.Time
	for _, r := range s.history {
		if oldest.IsZero() || r.StartedAt.Before(oldest) {
			oldest = r.StartedAt
		}
	}
	// Tagged so the survivors can be counted after sorting and truncating.
	merged := make([]taggedRun, 0, len(s.history)+len(runs))
	for _, r := range s.history {
		merged = append(merged, taggedRun{run: r})
	}
	for _, r := range runs {
		if r.Job == "" {
			continue
		}
		if !oldest.IsZero() && !r.StartedAt.After(oldest) {
			continue
		}
		merged = append(merged, taggedRun{run: r, restored: true})
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].run.StartedAt.After(merged[j].run.StartedAt)
	})
	if len(merged) > s.histCap {
		merged = merged[:s.histCap]
	}

	kept := 0
	s.history = make([]Run, 0, len(merged))
	for _, m := range merged {
		s.history = append(s.history, m.run)
		if m.restored {
			kept++
		}
	}
	return kept
}

// taggedRun marks a history entry as having come from disk, so WarmHistory can
// report how many restored runs survived the cap.
type taggedRun struct {
	run      Run
	restored bool
}
