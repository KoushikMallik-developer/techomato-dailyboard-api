package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/api"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/auth"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/limit"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/store"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/testdb"
)

// fakeAuth accepts "tok-<uid>" (verified), "later-<uid>" (signed in after now) and "unverified-<uid>".
type fakeAuth struct{}

func (fakeAuth) Verify(_ context.Context, tok string) (auth.User, error) {
	if uid, ok := strings.CutPrefix(tok, "tok-"); ok {
		return auth.User{UID: uid, Email: uid + "@x.y", Verified: true}, nil
	}
	if uid, ok := strings.CutPrefix(tok, "later-"); ok {
		return auth.User{UID: uid, Email: uid + "@x.y", Verified: true, SignedIn: time.Now().Add(time.Minute)}, nil
	}
	if uid, ok := strings.CutPrefix(tok, "unverified-"); ok {
		return auth.User{UID: uid, Email: uid + "@x.y"}, nil
	}
	return auth.User{}, auth.ErrInvalid
}

func newServer(t *testing.T, perMinute int) *httptest.Server {
	return serve(t, testdb.New(t), perMinute)
}

// serve starts one replica on the database.
func serve(t *testing.T, pool *pgxpool.Pool, perMinute int) *httptest.Server {
	s := &api.Server{Store: store.New(pool), Auth: fakeAuth{}, Limiter: &limit.Memory{PerMinute: perMinute, Now: time.Now},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Origins: []string{"https://app.example"}, Now: time.Now}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func do(t *testing.T, ts *httptest.Server, method, path, tok, body string) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, r)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out) //nolint:errcheck
	return res.StatusCode, out
}

func TestAPI(t *testing.T) {
	ts := newServer(t, 1000)
	if c, b := do(t, ts, "GET", "/health", "", ""); c != 200 || b["ok"] != true {
		t.Fatalf("health %d %v", c, b)
	}
	if c, _ := do(t, ts, "GET", "/v1/sync", "", ""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c, _ := do(t, ts, "GET", "/v1/sync", "bad", ""); c != 401 {
		t.Fatalf("bad token: %d", c)
	}
	if c, b := do(t, ts, "GET", "/v1/sync", "unverified-a", ""); c != 403 || b["error"] != "email_not_verified" {
		t.Fatalf("unverified: %d %v", c, b)
	}

	c, b := do(t, ts, "POST", "/v1/sync", "tok-a", `{"device":"phone-aaaa","changes":[{"col":"habits","id":"1","data":{"n":"Run","done":{"2026-12-13":1}}},{"col":"meta","id":"name","data":"K"}]}`)
	if c != 200 || len(b["applied"].([]any)) != 2 || len(b["conflicts"].([]any)) != 0 {
		t.Fatalf("push %d %v", c, b)
	}
	c, b = do(t, ts, "GET", "/v1/sync?since=0", "tok-a", "")
	if c != 200 || len(b["changes"].([]any)) != 2 || b["cursor"].(float64) != 2 {
		t.Fatalf("pull %d %v", c, b)
	}
	// Another user sees nothing.
	if _, b := do(t, ts, "GET", "/v1/sync", "tok-b", ""); len(b["changes"].([]any)) != 0 {
		t.Fatalf("user b sees %v", b)
	}
	// A stale edit is a conflict that carries the server copy.
	_, b = do(t, ts, "POST", "/v1/sync", "tok-a", `{"changes":[{"col":"habits","id":"1","data":{"n":"Walk"},"base":0}]}`)
	if cf := b["conflicts"].([]any); len(cf) != 1 || cf[0].(map[string]any)["data"].(map[string]any)["n"] != "Run" {
		t.Fatalf("conflict %v", b)
	}

	bad := map[string]string{
		"bad json":     `{"changes":`,
		"bad col":      `{"changes":[{"col":"no spaces","id":"1","data":1}]}`,
		"bad id":       `{"changes":[{"col":"a","id":"","data":1}]}`,
		"missing data": `{"changes":[{"col":"a","id":"1"}]}`,
		"null data":    `{"changes":[{"col":"a","id":"1","data":null}]}`,
		"neg base":     `{"changes":[{"col":"a","id":"1","data":1,"base":-1}]}`,
		"bad device":   `{"device":"x","changes":[]}`,
	}
	for name, body := range bad {
		if c, _ := do(t, ts, "POST", "/v1/sync", "tok-a", body); c != 400 {
			t.Errorf("%s: status %d", name, c)
		}
	}
	many := `{"changes":[` + strings.Repeat(`{"col":"a","id":"1","data":1},`, 500) + `{"col":"a","id":"1","data":1}]}`
	if c, _ := do(t, ts, "POST", "/v1/sync", "tok-a", many); c != 413 {
		t.Errorf("too many changes: %d", c)
	}
	big := `{"changes":[{"col":"a","id":"1","data":"` + strings.Repeat("x", 300<<10) + `"}]}`
	if c, _ := do(t, ts, "POST", "/v1/sync", "tok-a", big); c != 400 {
		t.Errorf("item too big: %d", c)
	}
	if c, _ := do(t, ts, "GET", "/v1/sync?since=-1", "tok-a", ""); c != 400 {
		t.Errorf("negative since: %d", c)
	}

	if c, _ := do(t, ts, "DELETE", "/v1/account", "tok-a", ""); c != 204 {
		t.Fatalf("delete account: %d", c)
	}
	// A sign-in from before the delete cannot put anything back, but can ask for the delete again.
	if c, _ := do(t, ts, "POST", "/v1/sync", "tok-a", `{"changes":[{"col":"a","id":"1","data":1}]}`); c != 401 {
		t.Fatalf("old sign-in pushed after delete: %d", c)
	}
	if c, _ := do(t, ts, "DELETE", "/v1/account", "tok-a", ""); c != 204 {
		t.Fatalf("delete again: %d", c)
	}
	if c, b := do(t, ts, "GET", "/v1/sync", "later-a", ""); c != 200 || len(b["changes"].([]any)) != 0 {
		t.Fatalf("data left after delete: %d %v", c, b)
	}
	// Versions of a recreated account start far above what the phones have seen.
	_, b = do(t, ts, "POST", "/v1/sync", "later-a", `{"changes":[{"col":"a","id":"1","data":1}]}`)
	if v := b["applied"].([]any)[0].(map[string]any)["ver"].(float64); v < 1e12 {
		t.Fatalf("version after delete: %v", v)
	}
}

func TestAccountCap(t *testing.T) {
	defer func(n int) { store.MaxRecords = n }(store.MaxRecords)
	store.MaxRecords = 2
	ts := newServer(t, 1000)
	if c, b := do(t, ts, "POST", "/v1/sync", "tok-a", `{"changes":[{"col":"a","id":"1","data":1},{"col":"a","id":"2","data":2}]}`); c != 200 {
		t.Fatalf("up to the cap: %d %v", c, b)
	}
	if c, b := do(t, ts, "POST", "/v1/sync", "tok-a", `{"changes":[{"col":"a","id":"3","data":3}]}`); c != 413 || b["error"] != "too_many_items" {
		t.Fatalf("past the cap: %d %v", c, b)
	}
	if c, _ := do(t, ts, "POST", "/v1/sync", "tok-b", `{"changes":[{"col":"a","id":"1","data":1}]}`); c != 200 {
		t.Fatalf("another account is not affected: %d", c)
	}
	// Items already held can still be changed or deleted.
	if c, b := do(t, ts, "POST", "/v1/sync", "tok-a", `{"changes":[{"col":"a","id":"1","data":5,"base":1},{"col":"a","id":"2","del":true,"base":2}]}`); c != 200 || len(b["applied"].([]any)) != 2 {
		t.Fatalf("change at the cap: %d %v", c, b)
	}
}

func TestDeleteOnAnotherReplica(t *testing.T) {
	pool := testdb.New(t)
	a, b := serve(t, pool, 100), serve(t, pool, 100)
	push := `{"changes":[{"col":"a","id":"1","data":1}]}`
	do(t, b, "GET", "/v1/sync", "tok-a", "") // b now remembers the account
	if c, _ := do(t, a, "DELETE", "/v1/account", "tok-a", ""); c != 204 {
		t.Fatalf("delete account: %d", c)
	}
	if c, _ := do(t, b, "POST", "/v1/sync", "later-a", push); c != 500 {
		t.Fatalf("first push through the stale replica: %d", c)
	}
	if c, body := do(t, b, "POST", "/v1/sync", "later-a", push); c != 200 {
		t.Fatalf("second push: %d %v", c, body)
	}
}

func TestCORSAndRateLimit(t *testing.T) {
	ts := newServer(t, 3)
	req, _ := http.NewRequest("OPTIONS", ts.URL+"/v1/sync", nil)
	req.Header.Set("Origin", "https://app.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("preflight %d %v", res.StatusCode, res.Header)
	}
	req.Header.Set("Origin", "https://evil.example")
	res, _ = http.DefaultClient.Do(req)
	res.Body.Close()
	if res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unknown origin allowed")
	}
	for i := 0; i < 3; i++ {
		if c, _ := do(t, ts, "GET", "/v1/sync", "tok-r", ""); c != 200 {
			t.Fatalf("request %d: %d", i, c)
		}
	}
	if c, _ := do(t, ts, "GET", "/v1/sync", "tok-r", ""); c != 429 {
		t.Fatalf("fourth request: %d", c)
	}
}
