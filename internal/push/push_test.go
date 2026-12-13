package push

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/store"
)

func TestFCM(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/p1/messages:send" {
			t.Errorf("path %s", r.URL.Path)
		}
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b) //nolint:errcheck
		got = append(got, b)
		msg := b["message"].(map[string]any)
		switch msg["token"] {
		case "dead":
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"status":"NOT_FOUND","message":"Requested entity was not found.","details":[{"errorCode":"UNREGISTERED"}]}}`) //nolint:errcheck
		case "busy":
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"status":"UNAVAILABLE","message":"try later"}}`) //nolint:errcheck
		default:
			io.WriteString(w, `{"name":"x"}`) //nolint:errcheck
		}
	}))
	defer srv.Close()
	f := &FCM{ProjectID: "p1", BaseURL: srv.URL, Client: srv.Client()}
	res := f.Send(context.Background(), []Message{{Token: "ok", Title: "T", Body: "B", Loud: true}, {Token: "dead"}, {Token: "busy"}})
	if res[0].Err != nil || res[1].Err == nil || !res[1].Gone || res[2].Err == nil || res[2].Gone {
		t.Fatalf("results %+v", res)
	}
	android := got[0]["message"].(map[string]any)["android"].(map[string]any)["notification"].(map[string]any)
	if android["channel_id"] != AlarmChannel || android["sound"] != "alarm" {
		t.Fatalf("loud message should use the alarm channel: %v", android)
	}
}

func TestExpo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing access token")
		}
		var list []map[string]any
		json.NewDecoder(r.Body).Decode(&list) //nolint:errcheck
		out := make([]map[string]any, len(list))
		for i, m := range list {
			if m["to"] == "ExponentPushToken[dead]" {
				out[i] = map[string]any{"status": "error", "message": "gone", "details": map[string]string{"error": "DeviceNotRegistered"}}
			} else {
				out[i] = map[string]any{"status": "ok", "id": "x"}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": out}) //nolint:errcheck
	}))
	defer srv.Close()
	x := &Expo{URL: srv.URL, AccessToken: "tok", Client: srv.Client()}
	msgs := make([]Message, 150)
	for i := range msgs {
		msgs[i] = Message{Token: "ExponentPushToken[a]", Title: "t"}
	}
	msgs[120].Token = "ExponentPushToken[dead]"
	res := x.Send(context.Background(), msgs)
	for i, r := range res {
		if (i == 120) != r.Gone || (i == 120) != (r.Err != nil) {
			t.Fatalf("result %d: %+v", i, r)
		}
	}
}

type fakeQueue struct {
	due     []store.Due
	removed []string
	cleaned int
}

func (q *fakeQueue) TakeDue(context.Context, time.Time, int, time.Duration) ([]store.Due, error) {
	d := q.due
	q.due = nil
	return d, nil
}
func (q *fakeQueue) RemoveDevice(_ context.Context, id string) error {
	q.removed = append(q.removed, id)
	return nil
}
func (q *fakeQueue) Cleanup(context.Context, time.Time, int) error { q.cleaned++; return nil }

type fakeSender struct{ got []Message }

func (f *fakeSender) Send(_ context.Context, msgs []Message) []Result {
	f.got = append(f.got, msgs...)
	out := make([]Result, len(msgs))
	for i, m := range msgs {
		if m.Token == "dead" {
			out[i] = Result{Err: io.EOF, Gone: true}
		}
	}
	return out
}

type always struct{}

func (always) Acquire(context.Context, string, string, time.Duration) bool { return true }

func TestWorker(t *testing.T) {
	q := &fakeQueue{due: []store.Due{
		{DeviceID: "a", Kind: "fcm", Token: "t1", Title: "Bill"},
		{DeviceID: "b", Kind: "expo", Token: "t2", Title: "Doc"},
		{DeviceID: "c", Kind: "fcm", Token: "dead", Title: "x"},
		{DeviceID: "d", Kind: "fcm", Token: "t4", Title: "late", Stale: true},
		{DeviceID: "e", Kind: "none", Token: "", Title: "web"},
	}}
	fcm, expo := &fakeSender{}, &fakeSender{}
	w := &Worker{Queue: q, Senders: map[string]Sender{"fcm": fcm, "expo": expo}, Lease: always{}, Interval: time.Second, StaleAfter: time.Hour, TombstoneDays: 180, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: time.Now}
	if n := w.Tick(context.Background()); n != 2 {
		t.Fatalf("delivered %d, want 2", n)
	}
	if len(fcm.got) != 2 || len(expo.got) != 1 {
		t.Fatalf("fcm %d expo %d", len(fcm.got), len(expo.got))
	}
	if len(q.removed) != 1 || q.removed[0] != "c" {
		t.Fatalf("removed %v", q.removed)
	}
	if q.cleaned != 1 {
		t.Fatal("first tick should clean up")
	}
	w.Tick(context.Background())
	if q.cleaned != 1 {
		t.Fatal("cleanup runs once an hour")
	}
}
