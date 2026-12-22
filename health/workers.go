package health

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// Workers tracks a fixed set of background loops for one service instance.
// Register its Readiness method as a Check. The zero value is ready for use.
type Workers struct {
	mu     sync.RWMutex
	byName map[string]*Worker
}

// Worker represents one loop. Stop is terminal so a late result cannot
// make a stopped worker ready again.
type Worker struct {
	mu       sync.RWMutex
	required bool
	maxAge   time.Duration
	last     time.Time
	stopped  bool
}

type WorkerStatus struct {
	Required    bool
	Stopped     bool
	LastSuccess time.Time
	MaxAge      time.Duration
	Age         time.Duration
	Healthy     bool
}

// Register once at startup using stable component names, never request IDs.
// Required loops are unready until their first successful iteration.
func (w *Workers) Register(name string, required bool, maxAge time.Duration) (*Worker, error) {
	if strings.TrimSpace(name) == "" || maxAge <= 0 {
		return nil, errors.New("health: worker name and positive heartbeat age required")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.byName == nil {
		w.byName = make(map[string]*Worker)
	}
	if _, ok := w.byName[name]; ok {
		return nil, errors.New("health: duplicate worker")
	}
	worker := &Worker{required: required, maxAge: maxAge}
	w.byName[name] = worker
	return worker, nil
}

// Beat records a successful loop, including a successful poll with no work.
func (w *Worker) Beat() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped {
		w.last = time.Now()
	}
}

func (w *Worker) Stop() {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
}

func (w *Worker) status() WorkerStatus {
	w.mu.RLock()
	defer w.mu.RUnlock()
	s := WorkerStatus{Required: w.required, Stopped: w.stopped, MaxAge: w.maxAge, LastSuccess: w.last}
	if !w.last.IsZero() {
		s.Age = time.Since(w.last)
		s.Healthy = !w.stopped && s.Age <= w.maxAge
	}
	return s
}

// Snapshot includes optional workers even when they no longer report success.
func (w *Workers) Snapshot() map[string]WorkerStatus {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make(map[string]WorkerStatus, len(w.byName))
	for name, worker := range w.byName {
		out[name] = worker.status()
	}
	return out
}

// Readiness is safe to pass directly to Registry.Register.
func (w *Workers) Readiness(ctx context.Context) State {
	if ctx.Err() != nil {
		return Unhealthy
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, worker := range w.byName {
		if worker.required && !worker.status().Healthy {
			return Unhealthy
		}
	}
	return Healthy
}
