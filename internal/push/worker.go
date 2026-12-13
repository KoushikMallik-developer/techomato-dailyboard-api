package push

import (
	"context"
	"log/slog"
	"time"

	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/store"
)

// Queue is the part of the store the worker uses.
type Queue interface {
	TakeDue(ctx context.Context, now time.Time, limit int, staleAfter time.Duration) ([]store.Due, error)
	RemoveDevice(ctx context.Context, id string) error
	Cleanup(ctx context.Context, now time.Time, tombstoneDays int) error
}

// Lease lets one replica send at a time (limit.Lease).
type Lease interface {
	Acquire(ctx context.Context, name, holder string, ttl time.Duration) bool
}

// Worker sends due reminders on a timer.
type Worker struct {
	Queue         Queue
	Senders       map[string]Sender // by device kind: "fcm", "expo"
	Lease         Lease
	Holder        string
	Interval      time.Duration
	StaleAfter    time.Duration // a reminder later than this is dropped instead of sent (server was down)
	TombstoneDays int
	Log           *slog.Logger
	Now           func() time.Time

	lastCleanup time.Time
}

// Run ticks until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick sends everything that is due now. It returns how many messages were delivered.
func (w *Worker) Tick(ctx context.Context) int {
	if !w.Lease.Acquire(ctx, "push-worker", w.Holder, 3*w.Interval) {
		return 0
	}
	now := w.Now()
	if now.Sub(w.lastCleanup) > time.Hour {
		if err := w.Queue.Cleanup(ctx, now, w.TombstoneDays); err != nil {
			w.Log.Error("cleanup", "err", err)
		} else {
			w.lastCleanup = now
		}
	}
	sent := 0
	for round := 0; round < 20; round++ { // up to 4000 per tick, then let the next tick continue
		due, err := w.Queue.TakeDue(ctx, now, 200, w.StaleAfter)
		if err != nil {
			w.Log.Error("take due reminders", "err", err)
			return sent
		}
		if len(due) == 0 {
			return sent
		}
		byKind := map[string][]store.Due{}
		for _, d := range due {
			if d.Stale || d.Token == "" {
				continue
			}
			byKind[d.Kind] = append(byKind[d.Kind], d)
		}
		for kind, list := range byKind {
			s, ok := w.Senders[kind]
			if !ok {
				continue
			}
			msgs := make([]Message, len(list))
			for i, d := range list {
				msgs[i] = Message{Token: d.Token, Title: d.Title, Body: d.Body, Loud: d.Loud}
			}
			gone := map[string]bool{}
			for i, r := range s.Send(ctx, msgs) {
				switch {
				case r.Gone:
					gone[list[i].DeviceID] = true
				case r.Err != nil:
					w.Log.Warn("push failed", "kind", kind, "device", list[i].DeviceID, "err", r.Err)
				default:
					sent++
				}
			}
			for id := range gone {
				if err := w.Queue.RemoveDevice(ctx, id); err != nil {
					w.Log.Error("remove device", "err", err)
				}
			}
		}
		if len(due) < 200 {
			return sent
		}
	}
	return sent
}
