package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/store"
	"github.com/KoushikMallik-developer/techomato-dailyboard-api/internal/testdb"
)

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func setup(t *testing.T) (*store.Store, context.Context) {
	pool := testdb.New(t)
	s := store.New(pool)
	ctx := context.Background()
	for _, u := range []string{"u1", "u2"} {
		if err := s.EnsureUser(ctx, u, u+"@x.y", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return s, ctx
}

func TestPushPullAndConflicts(t *testing.T) {
	s, ctx := setup(t)
	ap, cf, err := s.Push(ctx, "u1", "phoneA", []store.Change{
		{Col: "habits", ID: "1", Data: raw(`{"n":"Run"}`)},
		{Col: "habits", ID: "2", Data: raw(`{"n":"Read"}`)},
		{Col: "meta", ID: "name", Data: raw(`"Koushik"`)},
	})
	if err != nil || len(cf) != 0 || len(ap) != 3 || ap[0].Ver != 1 || ap[2].Ver != 3 {
		t.Fatalf("first push: %v %v %v", ap, cf, err)
	}
	// Another user's data never shows up.
	if _, _, err := s.Push(ctx, "u2", "x", []store.Change{{Col: "habits", ID: "1", Data: raw(`{"n":"Other"}`)}}); err != nil {
		t.Fatal(err)
	}
	p, err := s.Pull(ctx, "u1", 0, 10, false)
	if err != nil || len(p.Changes) != 3 || p.Cursor != 3 || p.More {
		t.Fatalf("pull: %+v %v", p, err)
	}
	// Phone B edits habit 1 without having seen version 1: conflict, stored copy comes back.
	_, cf, _ = s.Push(ctx, "u1", "phoneB", []store.Change{{Col: "habits", ID: "1", Data: raw(`{"n":"Walk"}`)}})
	if len(cf) != 1 || cf[0].Ver != 1 || string(cf[0].Data) != `{"n": "Run"}` {
		t.Fatalf("expected conflict with stored copy, got %+v", cf)
	}
	// Same content again (a retry after a lost reply) is not a conflict.
	ap, cf, _ = s.Push(ctx, "u1", "phoneA", []store.Change{{Col: "habits", ID: "1", Data: raw(`{ "n" : "Run" }`)}})
	if len(cf) != 0 || ap[0].Ver != 1 {
		t.Fatalf("retry should be applied at the old version: %v %v", ap, cf)
	}
	// With the right base the edit is saved under the next version.
	ap, cf, _ = s.Push(ctx, "u1", "phoneB", []store.Change{{Col: "habits", ID: "1", Data: raw(`{"n":"Walk"}`), Base: 1}})
	if len(cf) != 0 || ap[0].Ver != 4 {
		t.Fatalf("edit: %v %v", ap, cf)
	}
	// Delete, then a fresh phone (since 0) does not get the marker but a phone that had it does.
	ap, _, _ = s.Push(ctx, "u1", "phoneA", []store.Change{{Col: "habits", ID: "2", Del: true, Base: 2}})
	if ap[0].Ver != 5 {
		t.Fatalf("delete version %v", ap)
	}
	p, _ = s.Pull(ctx, "u1", 0, 10, false)
	for _, r := range p.Changes {
		if r.ID == "2" && r.Col == "habits" {
			t.Fatal("full pull should skip deleted items")
		}
	}
	p, _ = s.Pull(ctx, "u1", 3, 10, false)
	if len(p.Changes) != 2 || !p.Changes[1].Del || p.Changes[1].Data != nil || p.Cursor != 5 {
		t.Fatalf("pull after 3: %+v", p)
	}
	// Paging.
	p, _ = s.Pull(ctx, "u1", 0, 1, false)
	if len(p.Changes) != 1 || !p.More || p.Cursor != p.Changes[0].Ver {
		t.Fatalf("paging: %+v", p)
	}
	// Nothing new: the cursor stays.
	p, _ = s.Pull(ctx, "u1", 5, 10, false)
	if len(p.Changes) != 0 || p.Cursor != 5 {
		t.Fatalf("empty pull: %+v", p)
	}
	// Unknown user.
	if _, _, err := s.Push(ctx, "nobody", "", []store.Change{{Col: "a", ID: "1", Data: raw(`1`)}}); err != store.ErrNotFound {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestConcurrentPushesKeepOrder(t *testing.T) {
	s, ctx := setup(t)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, _, err := s.Push(ctx, "u1", "d", []store.Change{{Col: "notes", ID: fmt.Sprintf("%d-%d", g, i), Data: raw(`{}`)}}); err != nil {
					t.Error(err)
				}
			}
		}(g)
	}
	// A reader pulling while writers run must still end up with every item exactly once.
	seen := map[string]bool{}
	cursor := int64(0)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for finished := false; ; {
		select {
		case <-done:
			finished = true
		default:
		}
		p, err := s.Pull(ctx, "u1", cursor, 7, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Changes {
			if seen[r.ID] {
				t.Fatalf("seen twice: %s", r.ID)
			}
			seen[r.ID] = true
			if r.Ver <= cursor {
				t.Fatalf("version went backwards")
			}
			cursor = r.Ver
		}
		if finished && !p.More {
			p, _ = s.Pull(ctx, "u1", cursor, 1000, false)
			if len(p.Changes) == 0 {
				break
			}
		}
	}
	if len(seen) != 80 || cursor != 80 {
		t.Fatalf("saw %d items, cursor %d", len(seen), cursor)
	}
}

func TestCleanupForcesReset(t *testing.T) {
	s, ctx := setup(t)
	s.Push(ctx, "u1", "", []store.Change{{Col: "a", ID: "1", Data: raw(`1`)}, {Col: "a", ID: "2", Data: raw(`2`)}}) //nolint:errcheck
	s.Push(ctx, "u1", "", []store.Change{{Col: "a", ID: "1", Del: true, Base: 1}})                                  //nolint:errcheck
	if err := s.Cleanup(ctx, time.Now().Add(200*24*time.Hour), 180); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Pull(ctx, "u1", 2, 10, false)
	if !p.Reset || len(p.Changes) != 1 || p.Changes[0].ID != "2" {
		t.Fatalf("a phone older than the cleanup should rebuild: %+v", p)
	}
	p, _ = s.Pull(ctx, "u1", 3, 10, false)
	if p.Reset {
		t.Fatal("an up-to-date phone needs no rebuild")
	}
	if p, _ = s.Pull(ctx, "u1", 2, 10, true); p.Reset {
		t.Fatal("a later page of a full download must not restart it")
	}
}

func TestDeleteUser(t *testing.T) {
	s, ctx := setup(t)
	s.Push(ctx, "u2", "", []store.Change{{Col: "a", ID: "1", Data: raw(`1`)}}) //nolint:errcheck
	if err := s.DeleteUser(ctx, "u2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Push(ctx, "u2", "", []store.Change{{Col: "a", ID: "2", Data: raw(`2`)}}); err != store.ErrNotFound {
		t.Fatalf("user still there: %v", err)
	}
	if p, _ := s.Pull(ctx, "u2", 0, 10, false); len(p.Changes) != 0 {
		t.Fatalf("data left behind: %+v", p)
	}
	if err := s.Cleanup(ctx, time.Now().Add(72*time.Hour), 180); err != nil {
		t.Fatal(err)
	}
}
