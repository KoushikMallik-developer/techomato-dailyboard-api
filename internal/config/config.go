// Package config reads the service settings from environment variables.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every setting the service reads at startup.
type Config struct {
	Host string // HOST, default 0.0.0.0
	Port string // PORT, default 8080

	DatabaseURL string // DATABASE_URL, required
	RedisURL    string // REDIS_URL, optional

	FirebaseProjectID      string // FIREBASE_PROJECT_ID, required
	FirebaseServiceAccount []byte // FIREBASE_SERVICE_ACCOUNT (raw JSON or base64), optional: needed only for FCM push
	ExpoAccessToken        string // EXPO_ACCESS_TOKEN, optional

	PushWorker    bool          // PUSH_WORKER, default true. Also runs the hourly cleanup of old delete markers: leave it on even with no push.
	PushInterval  time.Duration // PUSH_INTERVAL, default 20s
	CORSOrigins   []string      // CORS_ORIGINS, comma separated, default "*"
	RatePerMinute int           // RATE_LIMIT_PER_MINUTE, default 240
	TombstoneDays int           // TOMBSTONE_DAYS, default 180
}

// Load reads the environment. It returns an error that names every missing or bad setting.
func Load() (Config, error) {
	c := Config{
		Host:              env("HOST", "0.0.0.0"),
		Port:              env("PORT", "8080"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		RedisURL:          os.Getenv("REDIS_URL"),
		FirebaseProjectID: os.Getenv("FIREBASE_PROJECT_ID"),
		ExpoAccessToken:   os.Getenv("EXPO_ACCESS_TOKEN"),
		CORSOrigins:       splitList(env("CORS_ORIGINS", "*")),
	}
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.FirebaseProjectID == "" {
		errs = append(errs, errors.New("FIREBASE_PROJECT_ID is required"))
	}
	if sa := strings.TrimSpace(os.Getenv("FIREBASE_SERVICE_ACCOUNT")); sa != "" {
		b, err := decodeJSONOrBase64(sa)
		if err != nil {
			errs = append(errs, fmt.Errorf("FIREBASE_SERVICE_ACCOUNT: %w", err))
		}
		c.FirebaseServiceAccount = b
	}
	var err error
	if c.PushWorker, err = boolEnv("PUSH_WORKER", true); err != nil {
		errs = append(errs, err)
	}
	if c.PushInterval, err = durEnv("PUSH_INTERVAL", 20*time.Second); err != nil {
		errs = append(errs, err)
	}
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

func boolEnv(k string, def bool) (bool, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s: %q is not true or false", k, v)
	}
	return b, nil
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

func durEnv(k string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def, fmt.Errorf("%s: %q is not a duration like 20s", k, v)
	}
	return d, nil
}

// decodeJSONOrBase64 accepts a service account key pasted as JSON or as base64 of that JSON.
func decodeJSONOrBase64(s string) ([]byte, error) {
	if strings.HasPrefix(s, "{") {
		return []byte(s), nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("not JSON and not base64")
	}
	if !strings.HasPrefix(strings.TrimSpace(string(b)), "{") {
		return nil, errors.New("base64 does not decode to JSON")
	}
	return b, nil
}
