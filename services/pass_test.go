package services

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
)

func TestNewPassConfig(t *testing.T) {
	cases := []struct {
		tier      string
		days, max int
		want      PassConfig
		errHas    string
	}{
		{"", 0, -1, PassConfig{}, ""},
		{" ", 0, -1, PassConfig{}, ""},
		{" Silver ", 14, 0, PassConfig{"silver", 14, 0}, ""},
		{"silver", 0, 0, PassConfig{}, "PASS_DAYS"},
		{"silver", 366, 0, PassConfig{}, "PASS_DAYS"},
		{"silver", 1, 0, PassConfig{"silver", 1, 0}, ""},
		{"silver", 365, 3000, PassConfig{"silver", 365, 3000}, ""},
		{"silver", 14, -1, PassConfig{}, "PASS_MAX_ACTIVE"},
	}
	for _, c := range cases {
		got, err := newPassConfig(c.tier, c.days, c.max)
		if c.errHas == "" {
			if err != nil || got != c.want {
				t.Errorf("%+v: got %+v, %v", c, got, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.errHas) {
			t.Errorf("%+v: want error with %q, got %v", c, c.errHas, err)
		}
	}
	if (PassConfig{}).Enabled() || !(PassConfig{Tier: "silver"}).Enabled() {
		t.Error("Enabled must follow Tier")
	}
}

// passTestDB gives a database with the hand-made tables (patreon.member,
// billing, manual, tier) in a minimal shape, stub claims functions, and the
// real migration 9 applied. Real claim rules live in the helmfile repo's manual
// DDL; the tests check what migration 9 does with the sources.
func passTestDB(t *testing.T) *pg.DB {
	t.Helper()
	db := testDB(t)
	makeTable(t, db)
	for _, q := range []string{
		`DROP SCHEMA IF EXISTS pass, billing, manual CASCADE`,
		`DROP TABLE IF EXISTS public.tier CASCADE`,
		`DROP FUNCTION IF EXISTS public.get_member_claims_by_email(text), public.get_member_claims_by_patreon_id(text)`,
		`CREATE SCHEMA billing`,
		`CREATE SCHEMA manual`,
		`CREATE TABLE billing.member (email text NOT NULL, tier_id smallint NOT NULL,
			expire_at timestamptz NOT NULL, updated_at timestamptz DEFAULT now() NOT NULL, PRIMARY KEY (email, tier_id))`,
		`CREATE TABLE billing.payment (payment_id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text, tier_id smallint, status text)`,
		`CREATE TABLE manual.member (email text, tier_id smallint, expire_at timestamptz)`,
		`CREATE TABLE public.tier (tier_id smallint PRIMARY KEY, name text NOT NULL, download_rate bigint, vault_points bigint,
			site_noads bool NOT NULL DEFAULT false, embed_noads bool NOT NULL DEFAULT false)`,
		`INSERT INTO public.tier (tier_id, name) VALUES (0,'free'),(1,'bronze'),(2,'silver'),(3,'gold')`,
		`CREATE FUNCTION public.get_member_claims_by_email(_email text) RETURNS TABLE (tier_id smallint) LANGUAGE plpgsql AS $$
			BEGIN RETURN QUERY SELECT COALESCE(max(s.t), 0)::smallint FROM (
				SELECT m.tier_id t FROM manual.member m WHERE lower(m.email) = lower(_email) AND (m.expire_at IS NULL OR m.expire_at > now())
				UNION ALL SELECT p.tier_id FROM patreon."member" p WHERE lower(p.email) = lower(_email)
				UNION ALL SELECT b.tier_id FROM billing.member b WHERE lower(b.email) = lower(_email) AND b.expire_at > now()) s; END $$`,
		`CREATE FUNCTION public.get_member_claims_by_patreon_id(_pid text) RETURNS TABLE (tier_id smallint) LANGUAGE plpgsql AS $$
			BEGIN RETURN QUERY SELECT COALESCE(max(p.tier_id), 0)::smallint FROM patreon."member" p WHERE p.user_id = _pid; END $$`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
	}
	migrate(t, db)
	return db
}

func migrate(t *testing.T, db *pg.DB) {
	t.Helper()
	b, err := os.ReadFile("../migrations/9_pass.tx.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(b)); err != nil {
		t.Fatal(err)
	}
}

func seedPatron(t *testing.T, db *pg.DB, uid, email string, tierID int, total float64, trial bool) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO patreon."member" (user_id, email, tier, tier_id, total, pledge_cadence, started_at, trial)
		VALUES (NULLIF(?, ''), ?, 'x', ?, ?, 1, now(), ?)`, uid, email, tierID, total, trial); err != nil {
		t.Fatal(err)
	}
}

func seedCrypto(t *testing.T, db *pg.DB, email string, tierID int, expireAt time.Time, paymentStatus string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO billing.member (email, tier_id, expire_at) VALUES (?, ?, ?)`, email, tierID, expireAt); err != nil {
		t.Fatal(err)
	}
	if paymentStatus == "" {
		return
	}
	if _, err := db.Exec(`INSERT INTO billing.payment (email, tier_id, status) VALUES (?, ?, ?)`, email, tierID, paymentStatus); err != nil {
		t.Fatal(err)
	}
}

func seedManual(t *testing.T, db *pg.DB, email string, tierID int, expireAt *time.Time) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO manual.member (email, tier_id, expire_at) VALUES (?, ?, ?)`, email, tierID, expireAt); err != nil {
		t.Fatal(err)
	}
}

func fpHex(t *testing.T, db *pg.DB, email string) string {
	t.Helper()
	var h string
	if _, err := db.QueryOne(pg.Scan(&h), `SELECT encode(pass.fp(?), 'hex')`, email); err != nil {
		t.Fatal(err)
	}
	return h
}

// §6.1: functions are plpgsql because patreon.member, manual.member and tier are created by hand.
func TestPassMigrationWithoutManualTables(t *testing.T) {
	db := testDB(t) // patreon without member
	for _, q := range []string{
		`DROP SCHEMA IF EXISTS pass, billing, manual CASCADE`,
		`DROP TABLE IF EXISTS public.tier CASCADE`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	migrate(t, db)
	var n int
	if _, err := db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.link`); err != nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestPassFP(t *testing.T) {
	db := passTestDB(t)
	want := sha256.Sum256([]byte("a@example.com"))
	if got := fpHex(t, db, " A@Example.COM "); got != hex.EncodeToString(want[:]) {
		t.Fatalf("got %s", got)
	}
}

type tierKey struct {
	Tier int
	Key  string
}

func paid(t *testing.T, db *pg.DB, email, uid string) tierKey {
	t.Helper()
	var r tierKey
	if _, err := db.Query(&r, `SELECT tier_id AS tier, payer_key AS key FROM pass.paid_tier(NULLIF(?, ''), NULLIF(?, ''))`, email, uid); err != nil {
		t.Fatal(err)
	}
	return r
}

func seedPaid(t *testing.T, db *pg.DB) {
	t.Helper()
	now := time.Now()
	day := 24 * time.Hour
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	seedPatron(t, db, "PT", "t@x", 2, 0, true)
	seedPatron(t, db, "PZ", "z@x", 2, 0, false)
	seedPatron(t, db, "", "n@x", 2, 5, false)
	seedCrypto(t, db, "c@x", 3, now.Add(10*day), "finished")
	seedCrypto(t, db, "w@x", 3, now.Add(10*day), "waiting")
	seedCrypto(t, db, "e@x", 3, now.Add(-day), "finished")
	seedPatron(t, db, "P2", "d@x", 2, 5, false)
	seedCrypto(t, db, "d@x", 3, now.Add(10*day), "finished")
	seedPatron(t, db, "P3", "q@x", 2, 5, false)
	seedCrypto(t, db, "q@x", 2, now.Add(10*day), "finished")
	seedManual(t, db, "m@x", 3, nil)
}

func TestPassPaidTier(t *testing.T) {
	db := passTestDB(t)
	seedPaid(t, db)
	em := func(e string) string { return "email:" + fpHex(t, db, e) }
	for _, c := range []struct {
		email, uid string
		want       tierKey
	}{
		{"A@x ", "", tierKey{2, "patreon:P1"}},
		{"", "P1", tierKey{2, "patreon:P1"}},
		{"t@x", "", tierKey{}},
		{"z@x", "", tierKey{}},
		{"n@x", "", tierKey{2, em("n@x")}},
		{"c@x", "", tierKey{3, em("c@x")}},
		{"w@x", "", tierKey{}},
		{"e@x", "", tierKey{}},
		{"d@x", "P2", tierKey{3, em("d@x")}},
		{"q@x", "", tierKey{2, em("q@x")}}, // tie: ORDER BY tier_id DESC, payer_key
		{"m@x", "", tierKey{}},
		{"nobody@x", "", tierKey{}},
	} {
		if got := paid(t, db, c.email, c.uid); got != c.want {
			t.Errorf("paid(%q,%q)=%+v want %+v", c.email, c.uid, got, c.want)
		}
	}
}

func TestPassPayerPaidTier(t *testing.T) {
	db := passTestDB(t)
	seedPaid(t, db)
	yesterday := time.Now().Add(-24 * time.Hour)
	seedManual(t, db, "g@webtor.invalid", 2, nil)
	seedManual(t, db, "old@webtor.invalid", 2, &yesterday)
	for key, want := range map[string]int{
		"patreon:P1":                                 2,
		"email:" + fpHex(t, db, "c@x"):               3,
		"email:" + fpHex(t, db, "n@x"):               2,
		"tech:" + fpHex(t, db, "g@webtor.invalid"):   2,
		"tech:" + fpHex(t, db, "old@webtor.invalid"): 0,
		"tech:" + fpHex(t, db, "m@x"):                0,
		"patreon:nope":                               0,
		"bogus":                                      0,
	} {
		var got int
		if _, err := db.QueryOne(pg.Scan(&got), `SELECT pass.payer_paid_tier(?)`, key); err != nil || got != want {
			t.Errorf("%s: got %d err=%v want %d", key, got, err, want)
		}
	}
}

func TestPassGiverTier(t *testing.T) {
	db := passTestDB(t)
	seedPaid(t, db)
	yesterday := time.Now().Add(-24 * time.Hour)
	seedManual(t, db, "g@webtor.invalid", 2, nil)
	seedManual(t, db, "old@webtor.invalid", 2, &yesterday)
	type row struct {
		Tier      int
		Key       string
		Unlimited bool
	}
	giver := func(email string) []row {
		var r []row
		if _, err := db.Query(&r, `SELECT tier_id AS tier, payer_key AS key, unlimited FROM pass.giver_tier(NULLIF(?, ''), NULLIF(?, ''))`, email, ""); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := giver("a@x"); len(r) != 1 || r[0] != (row{2, "patreon:P1", false}) {
		t.Errorf("a@x: %+v", r)
	}
	if r := giver("G@webtor.invalid"); len(r) != 1 || r[0] != (row{2, "tech:" + fpHex(t, db, "g@webtor.invalid"), true}) {
		t.Errorf("g: %+v", r)
	}
	for _, e := range []string{"m@x", "old@webtor.invalid"} {
		if r := giver(e); len(r) != 0 {
			t.Errorf("%s: %+v", e, r)
		}
	}
}
