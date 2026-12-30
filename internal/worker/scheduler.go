// Package worker runs supervised background maintenance jobs for cmd/tokenhub-server:
// active channel health probing, snapshot reload fallback sync, and (in Stage 4+)
// dead-instance reservation recovery and subscription resets.
// Only internal/bootstrap/server may import this package.
package worker

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Job describes one periodic background task managed by Scheduler.
type Job struct {
	Name       string
	Interval   time.Duration
	RunOnStart bool
	Run        func(ctx context.Context) error
}

// Scheduler supervises periodic background jobs with panic recovery and clean shutdown.
type Scheduler struct {
	logger *slog.Logger
	mu     sync.Mutex
	jobs   []Job
}

func NewScheduler(logger *slog.Logger) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{logger: logger}
}

func (s *Scheduler) Add(job Job) {
	if job.Run == nil || job.Interval <= 0 {
		return
	}
	s.mu.Lock()
	s.jobs = append(s.jobs, job)
	s.mu.Unlock()
}

// Run starts all registered jobs and blocks until ctx is canceled and all workers exit.
func (s *Scheduler) Run(ctx context.Context) {
	s.mu.Lock()
	jobs := make([]Job, len(s.jobs))
	copy(jobs, s.jobs)
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func(j Job) {
			defer wg.Done()
			s.runJobLoop(ctx, j)
		}(job)
	}
	wg.Wait()
}

func (s *Scheduler) runJobLoop(ctx context.Context, job Job) {
	if job.RunOnStart {
		s.executeOnce(ctx, job)
	}
	ticker := time.NewTicker(job.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.executeOnce(ctx, job)
		}
	}
}

func (s *Scheduler) executeOnce(ctx context.Context, job Job) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("worker job panicked", "job", job.Name, "panic", r)
		}
	}()
	if err := job.Run(ctx); err != nil && ctx.Err() == nil {
		s.logger.Warn("worker job failed", "job", job.Name, "err", err)
	}
}
