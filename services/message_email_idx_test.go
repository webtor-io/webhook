package services

import (
	"strings"
	"testing"

	"github.com/go-pg/pg/v10"
)

// Migration 11 builds the e-mail index outside a transaction; a second run is a
// no-op, check 8's own query reads through it, and down drops it.
func TestMessageEmailIndexMigration(t *testing.T) {
	db := testDB(t)
	for i := 0; i < 2; i++ {
		applySQL(t, db, "11_message_email_idx.up.sql")
	}
	var valid bool
	if _, err := db.QueryOne(pg.Scan(&valid), `SELECT indisvalid FROM pg_index
		WHERE indexrelid = to_regclass('patreon.message_member_email_lower_idx')`); err != nil {
		t.Fatal(err)
	}
	if !valid {
		t.Fatal("message_member_email_lower_idx is not valid")
	}

	conn := db.Conn()
	defer conn.Close()
	if _, err := conn.Exec(`SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	var plan string
	if _, err := conn.QueryOne(pg.Scan(&plan), `EXPLAIN (FORMAT JSON) `+patreonHistoryByEmail, "a@example.org"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "message_member_email_lower_idx") {
		t.Fatalf("check 8 by e-mail does not read through the index: %s", plan)
	}

	applySQL(t, db, "11_message_email_idx.down.sql")
	var left bool
	if _, err := db.QueryOne(pg.Scan(&left), `SELECT to_regclass('patreon.message_member_email_lower_idx') IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	if left {
		t.Fatal("down left the index")
	}
}
