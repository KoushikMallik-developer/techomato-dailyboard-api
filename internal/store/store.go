// Package store keeps users and their synced items in PostgreSQL.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when a device does not exist or belongs to someone else.
var ErrNotFound = errors.New("not found")

// ErrDeleted is returned when the account was deleted after the caller signed in.
var ErrDeleted = errors.New("account deleted")

// ErrTooMany is returned when a push would take the account past MaxRecords.
var ErrTooMany = errors.New("too many items")

// MaxRecords is how many items one account may hold, deleted markers included until they are cleaned up.
// shortcut: counts items, not bytes, so the worst case is MaxRecords times the 256 KB item limit; add a byte count if abuse shows up.
var MaxRecords = 20000

// Store wraps the database pool.
type Store struct{ pool *pgxpool.Pool }

// New returns a Store on the pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// EnsureUser creates the user row on first contact and refreshes the email and last-seen time.
// A deleted account comes back only for a sign-in made after the delete, and then counts changes from the current time,
// so its versions stay above every cursor the user's phones still hold.
func (s *Store) EnsureUser(ctx context.Context, uid, email string, signedIn time.Time) error {
	t, err := s.pool.Exec(ctx, `INSERT INTO users (uid, email, ver)
		SELECT $1::text, $2::text, CASE WHEN d.uid IS NULL THEN 0 ELSE (extract(epoch FROM now()) * 1000)::bigint END
		FROM (SELECT 1) one LEFT JOIN deleted_users d ON d.uid = $1::text
		WHERE d.uid IS NULL OR d.at < $3::timestamptz
		ON CONFLICT (uid) DO UPDATE SET email = EXCLUDED.email, seen_at = now()`, uid, email, signedIn)
	if err == nil && t.RowsAffected() == 0 {
		return ErrDeleted
	}
	return err
}

// Change is one item a phone sends: new data, or a delete. Base is the version the phone last saw (0 for a new item).
type Change struct {
	Col  string          `json:"col"`
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data,omitempty"`
	Del  bool            `json:"del,omitempty"`
	Base int64           `json:"base"`
}

// Record is one item as stored on the server.
type Record struct {
	Col  string          `json:"col"`
	ID   string          `json:"id"`
	Ver  int64           `json:"ver"`
	Data json.RawMessage `json:"data,omitempty"`
	Del  bool            `json:"del,omitempty"`
}

// Applied tells the phone the version a change was saved under.
type Applied struct {
	Col string `json:"col"`
	ID  string `json:"id"`
	Ver int64  `json:"ver"`
}

type key struct{ col, id string }

// Push saves changes for a user. A change whose base does not match the stored version is a conflict:
// it is not saved, and the stored item is returned so the phone can merge and send again.
// Saving the same content twice (a retry after a lost reply) is not a conflict.
func (s *Store) Push(ctx context.Context, uid, device string, changes []Change) ([]Applied, []Record, error) {
	// Later changes to the same item in one batch replace earlier ones.
	order := make([]key, 0, len(changes))
	last := make(map[key]Change, len(changes))
	for _, c := range changes {
		k := key{c.Col, c.ID}
		if _, seen := last[k]; !seen {
			order = append(order, k)
		}
		last[k] = c
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Locking the user row makes one user's saves run one after another, so versions are handed out in commit order
	// and a phone that pulls "after N" can never miss a change that commits later with a smaller number.
	var ver int64
	if err := tx.QueryRow(ctx, `SELECT ver FROM users WHERE uid = $1 FOR UPDATE`, uid).Scan(&ver); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	cols, ids := make([]string, len(order)), make([]string, len(order))
	for i, k := range order {
		cols[i], ids[i] = k.col, k.id
	}
	rows, err := tx.Query(ctx, `SELECT r.col, r.rid, r.ver, r.data, r.deleted FROM records r
		JOIN unnest($2::text[], $3::text[]) AS k(col, rid) ON r.col = k.col AND r.rid = k.rid
		WHERE r.uid = $1`, uid, cols, ids)
	if err != nil {
		return nil, nil, err
	}
	cur := make(map[key]Record, len(order))
	for rows.Next() {
		var r Record
		var data []byte
		if err := rows.Scan(&r.Col, &r.ID, &r.Ver, &data, &r.Del); err != nil {
			rows.Close()
			return nil, nil, err
		}
		r.Data = data
		cur[key{r.Col, r.ID}] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	fresh := 0 // items the server does not hold yet
	for _, k := range order {
		if _, ok := cur[k]; !ok {
			fresh++
		}
	}
	if fresh > 0 { // the user row is locked, so the count cannot change under us
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM records WHERE uid = $1`, uid).Scan(&n); err != nil {
			return nil, nil, err
		}
		if n+fresh > MaxRecords {
			return nil, nil, ErrTooMany
		}
	}

	applied := make([]Applied, 0, len(order))
	var conflicts []Record
	batch := &pgx.Batch{}
	for _, k := range order {
		c := last[k]
		old, exists := cur[k]
		if exists && old.Ver != c.Base {
			if same(old, c) {
				applied = append(applied, Applied{Col: k.col, ID: k.id, Ver: old.Ver})
			} else {
				conflicts = append(conflicts, old)
			}
			continue
		}
		ver++
		var data any
		if !c.Del {
			data = []byte(c.Data)
		}
		batch.Queue(`INSERT INTO records (uid, col, rid, ver, data, deleted, device, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, now())
			ON CONFLICT (uid, col, rid) DO UPDATE SET ver = EXCLUDED.ver, data = EXCLUDED.data, deleted = EXCLUDED.deleted, device = EXCLUDED.device, updated_at = now()`,
			uid, k.col, k.id, ver, data, c.Del, device)
		applied = append(applied, Applied{Col: k.col, ID: k.id, Ver: ver})
	}
	if batch.Len() > 0 {
		batch.Queue(`UPDATE users SET ver = $2, seen_at = now() WHERE uid = $1`, uid, ver)
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return applied, conflicts, nil
}

// same reports whether a change would store exactly what is already stored.
func same(old Record, c Change) bool {
	if old.Del || c.Del {
		return old.Del && c.Del
	}
	return jsonEqual(old.Data, c.Data)
}

func jsonEqual(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x) // map keys come out sorted, so equal content gives equal bytes
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// Page is one answer to a pull.
type Page struct {
	Changes []Record `json:"changes"`
	Cursor  int64    `json:"cursor"`
	More    bool     `json:"more"`
	Reset   bool     `json:"reset,omitempty"` // the phone's cursor is older than cleaned-up deletes: it must rebuild from this full list
}

// Pull returns the user's changes with a version above since, oldest first.
// full marks a later page of a download that started from nothing: it must not be restarted, or it could never finish.
func (s *Store) Pull(ctx context.Context, uid string, since int64, limit int, full bool) (Page, error) {
	p := Page{Changes: []Record{}, Cursor: since}
	if since > 0 && !full {
		var purged int64
		if err := s.pool.QueryRow(ctx, `SELECT purged_ver FROM users WHERE uid = $1`, uid).Scan(&purged); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return p, err
		}
		if since < purged {
			p.Reset, since, p.Cursor = true, 0, 0
		}
	}
	// A full rebuild only needs live items; deletes matter only to phones that already hold the item.
	rows, err := s.pool.Query(ctx, `SELECT col, rid, ver, data, deleted FROM records
		WHERE uid = $1 AND ver > $2 AND NOT ($2 = 0 AND deleted) ORDER BY ver LIMIT $3`, uid, since, limit+1)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Record
		var data []byte
		if err := rows.Scan(&r.Col, &r.ID, &r.Ver, &data, &r.Del); err != nil {
			return p, err
		}
		r.Data = data
		p.Changes = append(p.Changes, r)
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	if len(p.Changes) > limit {
		p.Changes, p.More = p.Changes[:limit], true
	}
	if n := len(p.Changes); n > 0 {
		p.Cursor = p.Changes[n-1].Ver
	}
	return p, nil
}

// DeleteUser removes the user and everything stored for them, and remembers when.
func (s *Store) DeleteUser(ctx context.Context, uid string) error {
	_, err := s.pool.Exec(ctx, `WITH mark AS (INSERT INTO deleted_users (uid) VALUES ($1) ON CONFLICT (uid) DO UPDATE SET at = now())
		DELETE FROM users WHERE uid = $1`, uid)
	return err
}

// Cleanup removes deleted-item and deleted-account markers older than tombstoneDays,
// remembering the highest removed version so a phone that was away longer than that rebuilds instead of keeping deleted items.
func (s *Store) Cleanup(ctx context.Context, now time.Time, tombstoneDays int) error {
	cut := now.Add(-time.Duration(tombstoneDays) * 24 * time.Hour)
	_, err := s.pool.Exec(ctx, `WITH gone AS (
			DELETE FROM records WHERE deleted AND updated_at < $1 RETURNING uid, ver),
		top AS (SELECT uid, max(ver) AS ver FROM gone GROUP BY uid)
		UPDATE users u SET purged_ver = GREATEST(u.purged_ver, top.ver) FROM top WHERE u.uid = top.uid`, cut)
	if err != nil {
		return fmt.Errorf("clean deleted items: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM deleted_users WHERE at < $1`, cut); err != nil {
		return fmt.Errorf("clean deleted accounts: %w", err)
	}
	return nil
}

// Ping checks the database for the health endpoint.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }
