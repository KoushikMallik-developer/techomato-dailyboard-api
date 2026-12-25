// Package api is the HTTP interface the DailyBoard app talks to.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/auth"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/limit"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/store"
)

// Backend is what the handlers need from the store.
type Backend interface {
	Ping(ctx context.Context) error
	EnsureUser(ctx context.Context, uid, email string, signedIn time.Time) error
	Push(ctx context.Context, uid, device string, changes []store.Change) ([]store.Applied, []store.Record, error)
	Pull(ctx context.Context, uid string, since int64, limit int, full bool) (store.Page, error)
	UserInfo(ctx context.Context, uid string) (store.Info, error)
	DeleteUser(ctx context.Context, uid string) error
	UpsertDevice(ctx context.Context, uid string, d store.Device) error
	DeleteDevice(ctx context.Context, uid, id string) error
	ReplaceReminders(ctx context.Context, uid, deviceID string, list []store.Reminder) error
}

// Limits on what one request may carry.
const (
	MaxBody      = 8 << 20   // bytes in a request body
	MaxChanges   = 500       // items in one push
	MaxItem      = 256 << 10 // bytes in one item
	MaxPull      = 1000      // items in one pull page
	DefaultPull  = 500
	MaxReminders = 500
)

// Server holds the handlers' dependencies.
type Server struct {
	Store    Backend
	Auth     auth.Verifier
	Limiter  limit.Limiter
	Log      *slog.Logger
	Origins  []string // allowed browser origins; "*" allows any
	Now      func() time.Time
	Version  string
	known    sync.Map // uid -> time the user row was last refreshed
	knownTTL time.Duration
}

// Handler returns the routed handler with logging, panic recovery and CORS around it.
func (s *Server) Handler() http.Handler {
	if s.knownTTL == 0 {
		s.knownTTL = 10 * time.Minute
	}
	m := http.NewServeMux()
	m.HandleFunc("GET /health", s.health)
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"service": "techomato-dailyboard-api", "version": s.Version})
	})
	m.Handle("GET /v1/me", s.user(s.me))
	m.Handle("GET /v1/sync", s.user(s.pull))
	m.Handle("POST /v1/sync", s.user(s.push))
	m.Handle("POST /v1/devices", s.user(s.putDevice))
	m.Handle("DELETE /v1/devices/{id}", s.user(s.deleteDevice))
	m.Handle("PUT /v1/devices/{id}/reminders", s.user(s.putReminders))
	m.Handle("DELETE /v1/account", s.user(s.deleteAccount))
	return s.recover(s.cors(m))
}

type ctxKey struct{}

// user checks the Firebase token, requires a verified email, applies the rate limit and makes sure the user row exists.
// Deleting the account needs no row, so a delete whose reply was lost can be asked again.
func (s *Server) user(next func(http.ResponseWriter, *http.Request, auth.User)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		tok, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || tok == "" {
			fail(w, http.StatusUnauthorized, "unauthorized", "Sign in first.")
			return
		}
		u, err := s.Auth.Verify(r.Context(), tok)
		if err != nil {
			if !errors.Is(err, auth.ErrInvalid) {
				s.Log.Error("verify token", "err", err)
			}
			fail(w, http.StatusUnauthorized, "unauthorized", "Your sign-in has expired. Sign in again.")
			return
		}
		if !u.Verified {
			fail(w, http.StatusForbidden, "email_not_verified", "Verify your email address first.")
			return
		}
		if !s.Limiter.Allow(r.Context(), u.UID) {
			w.Header().Set("Retry-After", "60")
			fail(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again in a minute.")
			return
		}
		deleting := r.Method == http.MethodDelete && r.URL.Path == "/v1/account"
		if t, ok := s.known.Load(u.UID); !deleting && (!ok || s.Now().Sub(t.(time.Time)) > s.knownTTL) {
			err := s.Store.EnsureUser(r.Context(), u.UID, u.Email, u.SignedIn)
			if errors.Is(err, store.ErrDeleted) {
				fail(w, http.StatusUnauthorized, "unauthorized", "This account's data was deleted. Sign in again.")
				return
			}
			if err != nil {
				s.serverError(w, "ensure user", err)
				return
			}
			s.known.Store(u.UID, s.Now())
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
		next(w, r, u)
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "database unreachable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, u auth.User) {
	info, err := s.Store.UserInfo(r.Context(), u.UID)
	if err != nil {
		s.serverError(w, "user info", err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) pull(w http.ResponseWriter, r *http.Request, u auth.User) {
	q := r.URL.Query()
	since, err := strconv.ParseInt(q.Get("since"), 10, 64)
	if q.Get("since") == "" {
		since, err = 0, nil
	}
	if err != nil || since < 0 {
		fail(w, http.StatusBadRequest, "bad_request", "since must be a whole number, 0 or more.")
		return
	}
	n := DefaultPull
	if v := q.Get("limit"); v != "" {
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > MaxPull {
			fail(w, http.StatusBadRequest, "bad_request", "limit must be 1 to 1000.")
			return
		}
	}
	p, err := s.Store.Pull(r.Context(), u.UID, since, n, q.Get("full") == "1")
	if err != nil {
		s.serverError(w, "pull", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

var (
	colRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)
	idRe     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,80}$`)
	deviceRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
)

type pushBody struct {
	Device  string         `json:"device"`
	Changes []store.Change `json:"changes"`
}

func (s *Server) push(w http.ResponseWriter, r *http.Request, u auth.User) {
	var b pushBody
	if !readJSON(w, r, &b) {
		return
	}
	if b.Device != "" && !deviceRe.MatchString(b.Device) {
		fail(w, http.StatusBadRequest, "bad_request", "device is not a valid id.")
		return
	}
	if len(b.Changes) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"applied": []any{}, "conflicts": []any{}})
		return
	}
	if len(b.Changes) > MaxChanges {
		fail(w, http.StatusRequestEntityTooLarge, "too_many_changes", "Send at most 500 changes at a time.")
		return
	}
	for i := range b.Changes {
		c := &b.Changes[i]
		if msg := checkChange(c); msg != "" {
			fail(w, http.StatusBadRequest, "bad_change", "Change "+strconv.Itoa(i)+": "+msg)
			return
		}
	}
	applied, conflicts, err := s.Store.Push(r.Context(), u.UID, b.Device, b.Changes)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.known.Delete(u.UID) // another replica deleted the account: check again on the next request
		}
		s.serverError(w, "push", err)
		return
	}
	if conflicts == nil {
		conflicts = []store.Record{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": applied, "conflicts": conflicts})
}

func checkChange(c *store.Change) string {
	if !colRe.MatchString(c.Col) {
		return "col must be letters, digits or _ (up to 32)."
	}
	if !idRe.MatchString(c.ID) {
		return "id must be 1 to 80 letters, digits or _ . : -"
	}
	if c.Base < 0 {
		return "base must be 0 or more."
	}
	if c.Del {
		c.Data = nil
		return ""
	}
	if len(c.Data) == 0 || string(c.Data) == "null" {
		return "data is required unless del is true."
	}
	if len(c.Data) > MaxItem {
		return "item is larger than 256 KB."
	}
	if !json.Valid(c.Data) {
		return "data is not valid JSON."
	}
	return ""
}

func (s *Server) putDevice(w http.ResponseWriter, r *http.Request, u auth.User) {
	var d store.Device
	if !readJSON(w, r, &d) {
		return
	}
	switch {
	case !deviceRe.MatchString(d.ID):
		fail(w, http.StatusBadRequest, "bad_request", "id must be 8 to 64 letters, digits, _ or -.")
	case d.Platform != "android" && d.Platform != "ios" && d.Platform != "web":
		fail(w, http.StatusBadRequest, "bad_request", "platform must be android, ios or web.")
	case d.Kind != "fcm" && d.Kind != "expo" && d.Kind != "none":
		fail(w, http.StatusBadRequest, "bad_request", "kind must be fcm, expo or none.")
	case len(d.Token) > 4096 || (d.Kind != "none" && d.Token == ""):
		fail(w, http.StatusBadRequest, "bad_request", "token is missing or too long.")
	default:
		if d.Kind == "none" {
			d.Token = ""
		}
		if err := s.Store.UpsertDevice(r.Context(), u.UID, d); err != nil {
			s.serverError(w, "upsert device", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) deleteDevice(w http.ResponseWriter, r *http.Request, u auth.User) {
	err := s.Store.DeleteDevice(r.Context(), u.UID, r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, "delete device", err)
		return
	}
	w.WriteHeader(http.StatusNoContent) // already gone counts as done
}

func (s *Server) putReminders(w http.ResponseWriter, r *http.Request, u auth.User) {
	var b struct {
		Items []store.Reminder `json:"items"`
	}
	if !readJSON(w, r, &b) {
		return
	}
	if len(b.Items) > MaxReminders {
		fail(w, http.StatusRequestEntityTooLarge, "too_many_reminders", "Send at most 500 reminders.")
		return
	}
	now := s.Now()
	for i := range b.Items {
		it := &b.Items[i]
		it.At = time.UnixMilli(it.AtMS)
		if it.At.Before(now.Add(-time.Hour)) || it.At.After(now.Add(400*24*time.Hour)) {
			fail(w, http.StatusBadRequest, "bad_reminder", "Reminder "+strconv.Itoa(i)+": time must be within the next 400 days.")
			return
		}
		if it.Title == "" || utf8.RuneCountInString(it.Title) > 200 || utf8.RuneCountInString(it.Body) > 500 {
			fail(w, http.StatusBadRequest, "bad_reminder", "Reminder "+strconv.Itoa(i)+": title is required (up to 200 characters), body up to 500.")
			return
		}
	}
	err := s.Store.ReplaceReminders(r.Context(), u.UID, r.PathValue("id"), b.Items)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "unknown_device", "Register this device first.")
		return
	}
	if err != nil {
		s.serverError(w, "replace reminders", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"saved": len(b.Items)})
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request, u auth.User) {
	if err := s.Store.DeleteUser(r.Context(), u.UID); err != nil {
		s.serverError(w, "delete user", err)
		return
	}
	s.known.Delete(u.UID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) cors(next http.Handler) http.Handler {
	any := false
	allowed := map[string]bool{}
	for _, o := range s.Origins {
		if o == "*" {
			any = true
		}
		allowed[o] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && (any || allowed[o]) {
			w.Header().Set("Access-Control-Allow-Origin", o)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		defer func() {
			if p := recover(); p != nil {
				s.Log.Error("panic", "path", r.URL.Path, "panic", p)
				fail(sw, http.StatusInternalServerError, "server_error", "Something went wrong on the server.")
			}
			if r.URL.Path != "/health" {
				s.Log.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "ms", s.Now().Sub(start).Milliseconds())
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) { w.status = c; w.ResponseWriter.WriteHeader(c) }

func (s *Server) serverError(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	s.Log.Error(what, "err", err)
	fail(w, http.StatusInternalServerError, "server_error", "Something went wrong on the server.")
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusRequestEntityTooLarge, "too_large", "The request is larger than 8 MB.")
		} else {
			fail(w, http.StatusBadRequest, "bad_json", "The request body is not valid JSON.")
		}
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": code, "message": msg})
}
