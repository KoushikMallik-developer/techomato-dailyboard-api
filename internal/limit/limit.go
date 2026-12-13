// Package limit holds the request limiter and the push-worker lease, backed by Redis when it is configured
// and by memory otherwise (fine for one replica).
package limit

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limiter allows at most PerMinute requests per key in each clock minute.
type Limiter interface {
	Allow(ctx context.Context, key string) bool
}

// Lease lets one replica at a time run the push worker.
type Lease interface {
	Acquire(ctx context.Context, name, holder string, ttl time.Duration) bool
}

// Redis implements both on a Redis server.
type Redis struct {
	C         *redis.Client
	PerMinute int
	Now       func() time.Time
}

// Allow counts the request. If Redis fails the request is allowed: the limiter must never take the app down.
func (r *Redis) Allow(ctx context.Context, key string) bool {
	k := "dailyboard:rl:" + key + ":" + strconv.FormatInt(r.Now().Unix()/60, 10)
	n, err := r.C.Incr(ctx, k).Result()
	if err != nil {
		return true
	}
	if n == 1 {
		r.C.Expire(ctx, k, 90*time.Second)
	}
	return n <= int64(r.PerMinute)
}

// Acquire takes or renews the lease when it is free or already ours.
func (r *Redis) Acquire(ctx context.Context, name, holder string, ttl time.Duration) bool {
	k := "dailyboard:lease:" + name
	ok, err := r.C.SetNX(ctx, k, holder, ttl).Result()
	if err != nil {
		return true // no Redis: every replica works; the database still stops double sends
	}
	if ok {
		return true
	}
	cur, err := r.C.Get(ctx, k).Result()
	if err != nil {
		return false
	}
	if cur == holder {
		r.C.Expire(ctx, k, ttl)
		return true
	}
	return false
}

// Memory implements both in process.
type Memory struct {
	PerMinute int
	Now       func() time.Time

	mu     sync.Mutex
	minute int64
	counts map[string]int
}

// Allow counts the request in this minute's window.
func (m *Memory) Allow(_ context.Context, key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	min := m.Now().Unix() / 60
	if min != m.minute || m.counts == nil {
		m.minute, m.counts = min, map[string]int{}
	}
	m.counts[key]++
	return m.counts[key] <= m.PerMinute
}

// Acquire always succeeds: with one process there is nobody to share with.
func (m *Memory) Acquire(context.Context, string, string, time.Duration) bool { return true }
