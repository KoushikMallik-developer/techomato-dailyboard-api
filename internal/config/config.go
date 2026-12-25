// Package config reads the service settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds every setting the service reads at startup.
type Config struct {
	Host string // HOST, default 0.0.0.0
	Port string // PORT, default 8080

	DatabaseURL string // DATABASE_URL, required
	RedisURL    string // REDIS_URL, optional

	FirebaseProjectID string   // FIREBASE_PROJECT_ID, required
	CORSOrigins       []string // CORS_ORIGINS, comma separated, default "*"
	RatePerMinute     int      // RATE_LIMIT_PER_MINUTE, default 240
	TombstoneDays     int      // TOMBSTONE_DAYS, default 180
}

// Load reads the environment. It returns an error that names every missing or bad setting.
func Load() (Config, error) {
	c := Config{
		Host:              env("HOST", "0.0.0.0"),
		Port:              env("PORT", "8080"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		RedisURL:          os.Getenv("REDIS_URL"),
		FirebaseProjectID: os.Getenv("FIREBASE_PROJECT_ID"),
		CORSOrigins:       splitList(env("CORS_ORIGINS", "*")),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.FirebaseProjectID == "" {
		errs = append(errs, errors.New("FIREBASE_PROJECT_ID is required"))
	}
	var err error
	if c.RatePerMinute, err = intEnv("RATE_LIMIT_PER_MINUTE", 240); err != nil {
		errs = append(errs, err)
	}
	if c.TombstoneDays, err = intEnv("TOMBSTONE_DAYS", 180); err != nil {
		errs = append(errs, err)
	}
	return c, errors.Join(errs...)
}

// Addr is the listen address.
func (c Config) Addr() string { return c.Host + ":" + c.Port }

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func intEnv(k string, def int) (int, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def, fmt.Errorf("%s: %q is not a positive number", k, v)
	}
	return n, nil
}
