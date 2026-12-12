package services

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	uuid "github.com/satori/go.uuid"
)

// testDB connects to the disposable database in WEBHOOK_TEST_PG (a postgres://
// URL whose database name ends in _test) and gives it a minimal patreon
// schema: the real message_user_id, and a member_src with simplified rules
// (the latest message decides; active_patron counts). The rules themselves
// are checked against production data when member_src is applied; these tests
// check what the service does with them.
func testDB(t *testing.T) *pg.DB {
	t.Helper()
	url := os.Getenv("WEBHOOK_TEST_PG")
	if url == "" {
		t.Skip("WEBHOOK_TEST_PG not set")
	}
	opt, err := pg.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(opt.Database, "_test") {
		t.Fatalf("refusing database %q: the tests drop schema patreon, use one named *_test", opt.Database)
	}
	db := pg.Connect(opt)
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`DROP SCHEMA IF EXISTS patreon CASCADE`,
		`CREATE SCHEMA patreon`,
		`CREATE TABLE patreon.message (message_id uuid PRIMARY KEY, payload jsonb NOT NULL, event text NOT NULL,
			signature bytea NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT clock_timestamp())`,
		`CREATE FUNCTION patreon.message_user_id(p jsonb) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE
			AS $$ SELECT e ->> 'id' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'included') = 'array' THEN p -> 'included' END) e
			WHERE e ->> 'type' = 'user' LIMIT 1 $$`,
		`CREATE INDEX message_user_id_idx ON patreon.message (patreon.message_user_id(payload))`,
		`CREATE VIEW patreon.member_src AS
			SELECT user_id, email, 'Silver Backer'::text AS tier, 2::smallint AS tier_id, 1::float8 AS total,
				1 AS pledge_cadence, '2026-01-01'::timestamp AS started_at, false AS trial
			FROM (SELECT DISTINCT ON (patreon.message_user_id(payload)) patreon.message_user_id(payload) AS user_id,
					payload -> 'data' -> 'attributes' ->> 'email' AS email,
					payload -> 'data' -> 'attributes' ->> 'patron_status' AS st
				FROM patreon.message ORDER BY patreon.message_user_id(payload), created_at DESC) m
			WHERE st = 'active_patron'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
	}
	return db
}

func store(t *testing.T, db *pg.DB, uid, email, status string) uuid.UUID {
	t.Helper()
	id := uuid.NewV4()
	payload := `{"data":{"attributes":{"email":"` + email + `","patron_status":"` + status + `"}},"included":[{"type":"tier","id":"1"},{"type":"user","id":"` + uid + `"}]}`
	if uid == "" {
		payload = `{"data":{"attributes":{"email":"` + email + `"}}}`
	}
	if _, err := db.Exec(`INSERT INTO patreon.message (message_id, payload, event) VALUES (?, ?, 'members:update')`, id, payload); err != nil {
		t.Fatal(err)
	}
	return id
}

func members(t *testing.T, db *pg.DB) map[string]string {
	t.Helper()
	var rows []struct{ UserID, Email string }
	if _, err := db.Query(&rows, `SELECT user_id, email FROM patreon."member"`); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, r := range rows {
		m[r.UserID] = r.Email
	}
	return m
}

func makeTable(t *testing.T, db *pg.DB) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE patreon."member" AS SELECT * FROM patreon.member_src`,
		`CREATE UNIQUE INDEX member_user_id_unique ON patreon."member" (user_id)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemberKindFollowsTheDatabase(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE MATERIALIZED VIEW patreon."member" AS SELECT * FROM patreon.member_src`,
		`CREATE UNIQUE INDEX member_user_id_unique ON patreon."member" (user_id)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if table, err := memberIsTable(ctx, db); err != nil || table {
		t.Fatalf("matview: table=%v err=%v, want false", table, err)
	}
	if _, err := db.Exec(`DROP MATERIALIZED VIEW patreon."member"`); err != nil {
		t.Fatal(err)
	}
	makeTable(t, db)
	if table, err := memberIsTable(ctx, db); err != nil || !table {
		t.Fatalf("table: table=%v err=%v, want true", table, err)
	}
}

// A message recomputes its sender's row and nobody else's: another patron's
// row stays as it was, even when the rules now say otherwise, until the full
// rebuild.
func TestSyncPatronTouchesOnlyTheSender(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	makeTable(t, db)
	// B is an active patron whose row is out of date.
	store(t, db, "B", "b@new", "active_patron")
	if _, err := db.Exec(`INSERT INTO patreon."member" (user_id, email) VALUES ('B', 'stale@b')`); err != nil {
		t.Fatal(err)
	}

	id := store(t, db, "A", "a@x", "active_patron")
	if uid, err := syncPatron(ctx, db, id); err != nil || uid != "A" {
		t.Fatalf("sync: uid=%q err=%v", uid, err)
	}
	if got := members(t, db); got["A"] != "a@x" || got["B"] != "stale@b" || len(got) != 2 {
		t.Fatalf("after A paid: %v", got)
	}

	id = store(t, db, "A", "a2@x", "active_patron")
	if _, err := syncPatron(ctx, db, id); err != nil {
		t.Fatal(err)
	}
	if got := members(t, db); got["A"] != "a2@x" || len(got) != 2 {
		t.Fatalf("after A changed email: %v", got)
	}

	id = store(t, db, "A", "a2@x", "declined_patron")
	if _, err := syncPatron(ctx, db, id); err != nil {
		t.Fatal(err)
	}
	if got := members(t, db); len(got) != 1 || got["B"] != "stale@b" {
		t.Fatalf("after A declined: %v", got)
	}

	// A message with no patron in it changes nothing and is not an error.
	id = store(t, db, "", "nobody@x", "")
	if uid, err := syncPatron(ctx, db, id); err != nil || uid != "" {
		t.Fatalf("no patron: uid=%q err=%v", uid, err)
	}

	// The full rebuild applies the rules to everyone: B is brought up to date,
	// C appears.
	store(t, db, "C", "c@x", "active_patron")
	if err := rebuildMemberTable(ctx, db); err != nil {
		t.Fatal(err)
	}
	if got := members(t, db); len(got) != 2 || got["B"] != "b@new" || got["C"] != "c@x" {
		t.Fatalf("after the rebuild: %v", got)
	}
}

// The swap to the table holds the refresh lock. A refresh of the view that
// waited for that lock must find the table and leave it to the rebuild, not
// run REFRESH on it ("not a materialized view").
func TestRefreshViewFindsTheSwap(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE MATERIALIZED VIEW patreon."member" AS SELECT * FROM patreon.member_src`,
		`CREATE UNIQUE INDEX member_user_id_unique ON patreon."member" (user_id)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	swap := db.Conn()
	defer swap.Close()
	if _, err := swap.Exec(`SELECT pg_advisory_lock(?)`, memberRefreshLockKey); err != nil {
		t.Fatal(err)
	}
	type result struct {
		done, table bool
		err         error
	}
	got := make(chan result, 1)
	go func() {
		done, table, err := refreshView(ctx, db, true)
		got <- result{done, table, err}
	}()
	for i := 0; ; i++ {
		var waiting int
		if _, err := db.QueryOne(pg.Scan(&waiting), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if i == 250 {
			t.Fatal("the refresh never waited for the lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := swap.Exec(`DROP MATERIALIZED VIEW patreon."member"`); err != nil {
		t.Fatal(err)
	}
	makeTable(t, db)
	if _, err := swap.Exec(`SELECT pg_advisory_unlock(?)`, memberRefreshLockKey); err != nil {
		t.Fatal(err)
	}
	if r := <-got; r.err != nil || !r.table || r.done {
		t.Fatalf("refresh after the swap: done=%v table=%v err=%v, want table=true", r.done, r.table, r.err)
	}
}

// The rebuild computes its rows before it takes the lock, so per-patron
// updates do not wait for it, and it recomputes the patrons whose messages
// were stored while it computed: a slow member_src stands in for production's
// 15-35 s.
func TestRebuildComputesOutsideTheLock(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	makeTable(t, db)
	store(t, db, "A", "a@x", "active_patron")
	if _, err := db.Exec(`ALTER VIEW patreon.member_src RENAME TO member_src_fast`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE VIEW patreon.member_src AS SELECT f.* FROM patreon.member_src_fast f, (SELECT pg_sleep(1.5)) s`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rebuildMemberTable(ctx, db) }()
	time.Sleep(500 * time.Millisecond)
	var held int
	if _, err := db.QueryOne(pg.Scan(&held), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted`); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Error("the rebuild holds the lock while it computes")
	}
	store(t, db, "D", "d@x", "active_patron") // after the rebuild's snapshot
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := members(t, db); got["A"] != "a@x" || got["D"] != "d@x" || len(got) != 2 {
		t.Fatalf("after the rebuild: %v, want A and D", got)
	}
}
