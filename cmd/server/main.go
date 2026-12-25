// Command server runs the DailyBoard API: sync, account deletion and the hourly clean-up.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/api"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/auth"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/config"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/db"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/limit"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/store"
)

// version is set at build time: -ldflags "-X main.version=..."
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" { // for Docker HEALTHCHECK: the image has no curl
		os.Exit(healthcheck())
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	applied, err := db.Migrate(ctx, pool)
	if err != nil {
		return err
	}
	if len(applied) > 0 {
		log.Info("migrations applied", "files", applied)
	}
	st := store.New(pool)

	var lim limit.Limiter = &limit.Memory{PerMinute: cfg.RatePerMinute, Now: time.Now}
	if cfg.RedisURL != "" {
		opt, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			return fmt.Errorf("REDIS_URL: %w", err)
		}
		rc := redis.NewClient(opt)
		defer rc.Close()
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := rc.Ping(pctx).Err(); err != nil {
			log.Warn("redis not reachable now; requests are still served and limits fail open", "err", err)
		}
		cancel()
		r := &limit.Redis{C: rc, PerMinute: cfg.RatePerMinute, Now: time.Now}
		lim = r
	}

	// shortcut: every replica runs this; two at once can deadlock on the same rows, and the loser just tries again next hour.
	go func() {
		for {
			if err := st.Cleanup(ctx, time.Now(), cfg.TombstoneDays); err != nil {
				log.Error("cleanup", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()

	srv := &api.Server{Store: st, Auth: auth.NewFirebase(cfg.FirebaseProjectID), Limiter: lim, Log: log, Origins: cfg.CORSOrigins, Now: time.Now, Version: version}
	hs := &http.Server{Addr: cfg.Addr(), Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("listening", "addr", cfg.Addr(), "version", version)
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

func healthcheck() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	c := &http.Client{Timeout: 4 * time.Second}
	res, err := c.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return 1
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
