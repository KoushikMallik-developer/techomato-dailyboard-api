package limit

import (
	"os"

	"context"
	"github.com/redis/go-redis/v9"
	"testing"
	"time"
)

func TestMemory(t *testing.T) {
	now := time.Unix(600, 0)
	m := &Memory{PerMinute: 2, Now: func() time.Time { return now }}
	ctx := context.Background()
	if !m.Allow(ctx, "a") || !m.Allow(ctx, "a") || m.Allow(ctx, "a") {
		t.Fatal("third request in a minute should be refused")
	}
	if !m.Allow(ctx, "b") {
		t.Fatal("keys are counted apart")
	}
	now = now.Add(time.Minute)
	if !m.Allow(ctx, "a") {
		t.Fatal("a new minute starts a new count")
	}
}

func TestRedis(t *testing.T) {
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL not set")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opt)
	defer c.Close()
	ctx := context.Background()
	now := time.Unix(time.Now().Unix()/60*60, 0)
	r := &Redis{C: c, PerMinute: 2, Now: func() time.Time { return now }}
	key := "test-" + time.Now().Format("150405.000000")
	if !r.Allow(ctx, key) || !r.Allow(ctx, key) || r.Allow(ctx, key) {
		t.Fatal("third request should be refused")
	}
	if !r.Acquire(ctx, key, "a", time.Second) || r.Acquire(ctx, key, "b", time.Second) || !r.Acquire(ctx, key, "a", time.Second) {
		t.Fatal("lease should belong to the first holder")
	}
}
