package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	uuid "github.com/satori/go.uuid"
)

func TestNewPassConfig(t *testing.T) {
	cases := []struct {
		tier   string
		days   int
		want   PassConfig
		errHas string
	}{
		{"", 0, PassConfig{}, ""},
		{" ", 0, PassConfig{}, ""},
		{" Silver ", 14, PassConfig{"silver", 14}, ""},
		{"silver", 0, PassConfig{}, "PASS_DAYS"},
		{"silver", 366, PassConfig{}, "PASS_DAYS"},
		{"silver", 1, PassConfig{"silver", 1}, ""},
		{"silver", 365, PassConfig{"silver", 365}, ""},
	}
	for _, c := range cases {
		got, err := newPassConfig(c.tier, c.days)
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
// real migrations 9, 10 and 12 applied. Real claim rules live in the helmfile repo's
// manual DDL; the tests check what the migrations do with the sources.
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
		`INSERT INTO public.tier (tier_id, name) VALUES (0,'free'),(1,'bronze'),(2,'silver'),(3,'gold'),(6,'sparkling')`,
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

// migrate applies the pass migrations in order.
func migrate(t *testing.T, db *pg.DB) {
	t.Helper()
	applySQL(t, db, "9_pass.tx.up.sql")
	applySQL(t, db, "10_pass_manual_givers.tx.up.sql")
	applySQL(t, db, "12_tier_pass_links.tx.up.sql")
}

func applySQL(t *testing.T, db *pg.DB, file string) {
	t.Helper()
	b, err := os.ReadFile("../migrations/" + file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(b)); err != nil {
		t.Fatalf("%s: %v", file, err)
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

// §6.1 «Права»: openclaw_ro reads every column of pass.link but code, also when
// default privileges hand it new tables whole. Roles are cluster-wide: the role
// is created only when missing, and the default privileges are taken back.
func TestPassMigrationReadOnlyRoleWithoutCode(t *testing.T) {
	db := testDB(t)
	for _, q := range []string{
		`DROP SCHEMA IF EXISTS pass CASCADE`,
		`DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'openclaw_ro') THEN CREATE ROLE openclaw_ro; END IF; END $$`,
		`ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO openclaw_ro`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
	}
	t.Cleanup(func() {
		if _, err := db.Exec(`ALTER DEFAULT PRIVILEGES REVOKE SELECT ON TABLES FROM openclaw_ro`); err != nil {
			t.Error(err)
		}
	})
	migrate(t, db)

	var cols []struct {
		Name string
		Can  bool
	}
	if _, err := db.Query(&cols, `SELECT column_name AS name, has_column_privilege('openclaw_ro', 'pass.link', column_name, 'SELECT') AS can
		FROM information_schema.columns WHERE table_schema = 'pass' AND table_name = 'link' ORDER BY ordinal_position`); err != nil {
		t.Fatal(err)
	}
	if len(cols) < 2 {
		t.Fatalf("columns of pass.link: %+v", cols)
	}
	for _, c := range cols {
		if want := c.Name != "code"; c.Can != want {
			t.Errorf("openclaw_ro SELECT on pass.link.%s = %v, want %v", c.Name, c.Can, want)
		}
	}

	asRO := func(q string) error {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`SET LOCAL ROLE openclaw_ro`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(q)
		return err
	}
	for _, q := range []string{
		`SELECT count(*) FROM pass.link`,
		`SELECT recipient_user_id, redeemed_at, pass_expires_at, revoked_at FROM pass.link WHERE recipient_fp = pass.fp('a@example.com')`,
	} {
		if err := asRO(q); err != nil {
			t.Errorf("as openclaw_ro: %v: %s", err, q)
		}
	}
	for _, q := range []string{`SELECT code FROM pass.link`, `SELECT * FROM pass.link`} {
		if err := asRO(q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("as openclaw_ro: want permission denied, got %v: %s", err, q)
		}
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
	seedManual(t, db, "mold@x", 2, &yesterday)
	seedManual(t, db, " Mixed@X ", 2, nil)
	for key, want := range map[string]int{
		"patreon:P1":                                 2,
		"email:" + fpHex(t, db, "c@x"):               3,
		"email:" + fpHex(t, db, "n@x"):               2,
		"tech:" + fpHex(t, db, "g@webtor.invalid"):   2,
		"tech:" + fpHex(t, db, "old@webtor.invalid"): 0,
		"tech:" + fpHex(t, db, "m@x"):                0, // tech: is .invalid-only
		"manual:" + fpHex(t, db, "m@x"):              3, // active manual Gold
		"manual:" + fpHex(t, db, "mold@x"):           0, // expired
		"manual:" + fpHex(t, db, "g@webtor.invalid"): 0, // .invalid is tech:, never manual:
		"manual:" + fpHex(t, db, "mixed@x"):          2, // stored as " Mixed@X "
		"manual:zz":                                  0, // bad hex
		"patreon:nope":                               0,
		"bogus":                                      0,
	} {
		var got int
		if _, err := db.QueryOne(pg.Scan(&got), `SELECT pass.payer_paid_tier(?)`, key); err != nil || got != want {
			t.Errorf("%s: got %d err=%v want %d", key, got, err, want)
		}
	}
}

type giverRow struct {
	Tier      int
	Key       string
	Unlimited bool
}

func giverTier(t *testing.T, db *pg.DB, email, pid string) []giverRow {
	t.Helper()
	var r []giverRow
	if _, err := db.Query(&r, `SELECT tier_id AS tier, payer_key AS key, unlimited FROM pass.giver_tier(NULLIF(?, ''), NULLIF(?, ''))`, email, pid); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPassGiverTier(t *testing.T) {
	db := passTestDB(t)
	seedPaid(t, db)
	yesterday := time.Now().Add(-24 * time.Hour)
	seedManual(t, db, "g@webtor.invalid", 2, nil)
	seedManual(t, db, "old@webtor.invalid", 2, &yesterday)
	seedManual(t, db, "ms@x", 2, nil)
	seedManual(t, db, "mexp@x", 3, &yesterday)
	seedManual(t, db, "mb@x", 1, nil)
	seedManual(t, db, "m0@x", 0, nil)
	seedManual(t, db, "spark@x", 6, nil)
	seedPatron(t, db, "PS", "tie@x", 2, 5, false)
	seedManual(t, db, "tie@x", 2, nil)
	seedPatron(t, db, "PG", "up@x", 2, 5, false)
	seedManual(t, db, "up@x", 3, nil)
	seedManual(t, db, " Mixed@X ", 2, nil)
	seedManual(t, db, " G2@Webtor.INVALID ", 2, nil)
	seedPatron(t, db, "PM", "pm@x", 2, 0, false) // linked Patreon account, not paying
	seedManual(t, db, "PM@X ", 3, nil)
	man := func(e string) string { return "manual:" + fpHex(t, db, e) }
	for _, c := range []struct {
		email, pid, why string
		want            []giverRow
	}{
		{"a@x", "", "patreon Silver", []giverRow{{2, "patreon:P1", false}}},
		{"G@webtor.invalid", "", ".invalid: tech, unlimited", []giverRow{{2, "tech:" + fpHex(t, db, "g@webtor.invalid"), true}}},
		{"old@webtor.invalid", "", "expired .invalid", nil},
		{"m@x", "", "manual Gold gives under manual:", []giverRow{{3, man("m@x"), false}}},
		{" M@X ", "", "manual email is case/space-insensitive", []giverRow{{3, man("m@x"), false}}},
		{"ms@x", "", "manual Silver", []giverRow{{2, man("ms@x"), false}}},
		{"mexp@x", "", "expired manual Gold", nil},
		{"mb@x", "", "manual Bronze: a row, canGive refuses it", []giverRow{{1, man("mb@x"), false}}},
		{"m0@x", "", "manual tier 0", nil},
		{"spark@x", "", "manual sparkling", []giverRow{{6, man("spark@x"), false}}},
		{"tie@x", "", "patreon Silver + manual Silver: paid wins the tie", []giverRow{{2, "patreon:PS", false}}},
		{"up@x", "", "patreon Silver + manual Gold: higher tier wins", []giverRow{{3, man("up@x"), false}}},
		{"mixed@x", "", "stored email with case and spaces", []giverRow{{2, man("mixed@x"), false}}},
		{"g2@webtor.invalid", "", "stored .invalid with case and spaces: tech, unlimited", []giverRow{{2, "tech:" + fpHex(t, db, "g2@webtor.invalid"), true}}},
		{"acct@y", "PM", "manual row on the linked Patreon email", []giverRow{{3, man("pm@x"), false}}},
		{"acct@y", "", "no Patreon id: no manual row", nil},
	} {
		if r := giverTier(t, db, c.email, c.pid); !reflect.DeepEqual(r, c.want) {
			t.Errorf("%s (%q, pid %q): %+v, want %+v", c.why, c.email, c.pid, r, c.want)
		}
	}
}

// tierLimits reads public.tier.pass_links_per_month by tier name.
func tierLimits(t *testing.T, db *pg.DB) map[string]int {
	t.Helper()
	var rows []struct {
		Name  string
		Limit int
	}
	if _, err := db.Query(&rows, `SELECT name, pass_links_per_month AS "limit" FROM public.tier`); err != nil {
		t.Fatal(err)
	}
	m := map[string]int{}
	for _, r := range rows {
		m[r.Name] = r.Limit
	}
	return m
}

// The monthly limit is the giver tier's public.tier.pass_links_per_month (migration 12).
func TestPassLimitFromTier(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	if got, want := tierLimits(t, db), map[string]int{"free": 0, "bronze": 0, "silver": 3, "gold": 5, "sparkling": 5}; !reflect.DeepEqual(got, want) {
		t.Errorf("seeded %v, want %v", got, want)
	}
	if _, err := db.Exec(`UPDATE public.tier SET pass_links_per_month = -1 WHERE name = 'gold'`); err == nil {
		t.Error("a negative limit was accepted")
	}
	if _, err := db.Exec(`UPDATE public.tier SET pass_links_per_month = 2 WHERE name = 'gold'`); err != nil {
		t.Fatal(err)
	}
	seedPatron(t, db, "P3", "gold@x", 3, 15, false)
	if got := giver(t, p, "u3", "gold@x", ""); got.State != "active" || got.Limit != 2 {
		t.Errorf("gold at 2: %+v", got)
	}
	mustLink(t, p, "u3", "gold@x")
	mustLink(t, p, "u3", "gold@x")
	wantRefusal(t, p, "u3", "gold@x", "limit")
	// 0 = the tier cannot give, even above the pass tier
	if _, err := db.Exec(`UPDATE public.tier SET pass_links_per_month = 0 WHERE name = 'gold'`); err != nil {
		t.Fatal(err)
	}
	if got := giver(t, p, "u3", "gold@x", ""); got.State != "paused" || got.Limit != 0 {
		t.Errorf("gold at 0: %+v", got)
	}
	wantRefusal(t, p, "u3", "gold@x", "not_paying")
}

// Down of 12 drops the column; up again seeds it again.
func TestPassMigration12Down(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "12_tier_pass_links.tx.down.sql")
	var n int
	if _, err := db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'tier' AND column_name = 'pass_links_per_month'`); err != nil || n != 0 {
		t.Fatalf("after down: n=%d err=%v", n, err)
	}
	applySQL(t, db, "12_tier_pass_links.tx.up.sql")
	if got := tierLimits(t, db); got["silver"] != 3 || got["gold"] != 5 {
		t.Errorf("up again: %v", got)
	}
}

// Migration 12 alters public.tier, which every claims query reads: while its
// ALTER waits for a lock, every later reader of tier queues behind it. So both
// directions give up after a few seconds (lock_not_available, 55P03) instead of
// waiting; the transaction rolls back, the new pod fails to start and the old ones keep serving.
func TestPassMigration12LockTimeout(t *testing.T) {
	db := passTestDB(t)
	underLock := func(file string) {
		t.Helper()
		holder, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.Exec(`LOCK TABLE public.tier IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile("../migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		start := time.Now()
		err = db.RunInTransaction(ctx, func(tx *pg.Tx) error {
			_, err := tx.ExecContext(ctx, string(b))
			return err
		})
		var pe pg.Error
		if !errors.As(err, &pe) || pe.Field('C') != "55P03" {
			t.Fatalf("%s under a held lock: err=%v after %s, want lock_not_available (55P03)", file, err, time.Since(start).Round(time.Second))
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s gave up after %s, want a few seconds", file, d.Round(time.Second))
		}
	}
	underLock("12_tier_pass_links.tx.down.sql") // the column is there
	applySQL(t, db, "12_tier_pass_links.tx.down.sql")
	underLock("12_tier_pass_links.tx.up.sql")
}

// Down of migration 10 restores migration 9's rule: manual rows give nothing, .invalid still gives as tech:.
func TestPassMigration10Down(t *testing.T) {
	db := passTestDB(t)
	seedManual(t, db, "m@x", 3, nil)
	seedManual(t, db, "g@webtor.invalid", 2, nil)
	man, tech := "manual:"+fpHex(t, db, "m@x"), giverRow{2, "tech:" + fpHex(t, db, "g@webtor.invalid"), true}
	payer := func(key string) int {
		t.Helper()
		var n int
		if _, err := db.QueryOne(pg.Scan(&n), `SELECT pass.payer_paid_tier(?)`, key); err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func(stage string, wantMan []giverRow, wantPayer int) {
		t.Helper()
		if r := giverTier(t, db, "m@x", ""); !reflect.DeepEqual(r, wantMan) {
			t.Errorf("%s: manual giver %+v, want %+v", stage, r, wantMan)
		}
		if r := giverTier(t, db, "g@webtor.invalid", ""); len(r) != 1 || r[0] != tech {
			t.Errorf("%s: tech giver %+v", stage, r)
		}
		if n := payer(man); n != wantPayer {
			t.Errorf("%s: payer_paid_tier(manual:) = %d, want %d", stage, n, wantPayer)
		}
	}
	check("up", []giverRow{{3, man, false}}, 3)
	applySQL(t, db, "10_pass_manual_givers.tx.down.sql")
	check("down", nil, 0)
	applySQL(t, db, "10_pass_manual_givers.tx.up.sql")
	check("up again", []giverRow{{3, man, false}}, 3)
}

// ---- Task 3: Pass service, transport, POST /pass/giver ----

var testPassCfg = PassConfig{Tier: "silver", Days: 14}

type passEvents struct {
	mu  sync.Mutex
	got []UserUpdated
}

func (e *passEvents) add(m UserUpdated) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.got = append(e.got, m)
}

func newTestPass(t *testing.T, cfg PassConfig) (*Pass, *pg.DB, *passEvents) {
	t.Helper()
	db := passTestDB(t)
	ev := &passEvents{}
	return &Pass{db: db, cfg: cfg, publish: ev.add}, db, ev
}

func passDo(t *testing.T, p *Pass, method, path, body string) (int, []byte) {
	t.Helper()
	web := &Web{handler: http.NewServeMux()}
	p.RegisterHandlers(web)
	rec := httptest.NewRecorder()
	web.handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code, rec.Body.Bytes()
}

// insertLink: pass_tier_id 2, pass_days 14, expires_at = created_at + 30 days.
func insertLink(t *testing.T, db *pg.DB, payerKey, giverUserID string, createdAt time.Time) (linkID, code string) {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	code = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	if _, err := db.QueryOne(pg.Scan(&linkID), `INSERT INTO pass.link
		(link_id, code, giver_payer_key, giver_user_id, giver_tier_id, pass_tier_id, pass_days, created_at, expires_at)
		VALUES (gen_random_uuid(), ?0, ?1, ?2, 2, 2, 14, ?3::timestamptz, ?3::timestamptz + interval '30 days') RETURNING link_id::text`,
		code, payerKey, giverUserID, createdAt); err != nil {
		t.Fatal(err)
	}
	return linkID, code
}

func giver(t *testing.T, p *Pass, userID, email, pid string) passGiverResponse {
	t.Helper()
	body, _ := json.Marshal(passUserRequest{UserID: userID, Email: email, PatreonUserID: pid})
	code, out := passDo(t, p, "POST", "/pass/giver", string(body))
	if code != 200 {
		t.Fatalf("giver: %d %s", code, out)
	}
	var r passGiverResponse
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// No PG: db == nil — transport errors are answered before the database.
func TestPassTransport(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{"POST", "/pass/giver", `{"user_id":"u1","email":"a@x"}`},
		{"PUT", "/pass/link/" + uuid.NewV4().String(), `{"user_id":"u1","email":"a@x"}`},
		{"POST", "/pass/peek", `{"code":"X"}`},
		{"POST", "/pass/ending", `{"from":"2027-01-01T00:00:00Z","to":"2027-01-02T00:00:00Z"}`},
		{"POST", "/pass/redeem", `{"code":"X","user_id":"u2","email":"f@x","account_first_seen_at":"2026-12-20T00:00:00Z"}`},
	}
	for _, r := range routes {
		if c, _ := passDo(t, &Pass{cfg: PassConfig{}}, r.method, r.path, r.body); c != 503 {
			t.Errorf("%s %s without PASS_TIER: %d, want 503", r.method, r.path, c)
		}
		if c, _ := passDo(t, &Pass{cfg: testPassCfg}, r.method, r.path, "{"); c != 400 {
			t.Errorf("%s %s bad json: %d, want 400", r.method, r.path, c)
		}
	}
	p := &Pass{cfg: testPassCfg}
	for _, b := range []string{`{"user_id":"u1"}`, `{"email":"a@x"}`, `{"user_id":"","email":"a@x"}`} {
		if c, _ := passDo(t, p, "POST", "/pass/giver", b); c != 400 {
			t.Errorf("giver %s: %d, want 400", b, c)
		}
	}
	for path, bodies := range map[string][]string{
		"/pass/peek": {`{}`, `{"code":"  "}`},
		"/pass/ending": {`{}`, `{"to":"2027-01-02T00:00:00Z"}`,
			`{"from":"2027-01-02T00:00:00Z","to":"2027-01-02T00:00:00Z"}`,
			`{"from":"2027-01-02T00:00:00Z","to":"2027-01-01T00:00:00Z"}`},
	} {
		for _, b := range bodies {
			if c, _ := passDo(t, p, "POST", path, b); c != 400 {
				t.Errorf("%s %s: %d, want 400", path, b, c)
			}
		}
	}
}

func TestPassGiver(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	seedPatron(t, db, "P3", "gold@x", 3, 15, false)
	seedPatron(t, db, "PB", "b@x", 1, 2, false)
	seedManual(t, db, "g@webtor.invalid", 2, nil)

	if got, want := giver(t, p, "u1", "a@x", ""), (passGiverResponse{State: "active", TierID: 2, Limit: 3, Links: []passLink{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("silver: %+v", got)
	}
	if got := giver(t, p, "u3", "gold@x", ""); got.Limit != 5 || got.State != "active" || got.TierID != 3 {
		t.Errorf("gold: %+v", got)
	}
	if got := giver(t, p, "ug", "g@webtor.invalid", ""); got.State != "active" || got.Limit != 3 {
		t.Errorf("tech silver: %+v", got)
	}
	if got := giver(t, p, "ub", "b@x", ""); got.State != "none" || got.TierID != 1 || got.Limit != 0 || got.Links == nil {
		t.Errorf("bronze: %+v", got)
	}
	insertLink(t, db, "patreon:PX", "ux", time.Now())
	if got := giver(t, p, "ux", "x@x", ""); got.State != "paused" || got.TierID != 0 || len(got.Links) != 1 {
		t.Errorf("paused: %+v", got)
	}
	gold := &Pass{db: db, cfg: PassConfig{Tier: "gold", Days: 14}, publish: func(UserUpdated) {}}
	if got := giver(t, gold, "u1", "a@x", ""); got.State != "none" {
		t.Errorf("silver payer, gold pass: %+v", got)
	}
	for _, tier := range []string{"diamond", "free"} {
		bad := &Pass{db: db, cfg: PassConfig{Tier: tier, Days: 14}}
		if c, _ := passDo(t, bad, "POST", "/pass/giver", `{"user_id":"u1","email":"a@x"}`); c != 503 {
			t.Errorf("PASS_TIER=%s: %d, want 503", tier, c)
		}
	}
}

func TestPassGiverManual(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedManual(t, db, "ms@x", 2, nil)
	seedManual(t, db, "mg@x", 3, nil)
	seedManual(t, db, "spark@x", 6, nil)
	seedManual(t, db, "mb@x", 1, nil)
	if got, want := giver(t, p, "us", "ms@x", ""), (passGiverResponse{State: "active", TierID: 2, Limit: 3, Links: []passLink{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("manual silver: %+v", got)
	}
	if got := giver(t, p, "ug", "mg@x", ""); got.State != "active" || got.TierID != 3 || got.Limit != 5 {
		t.Errorf("manual gold: %+v", got)
	}
	if got := giver(t, p, "usp", "spark@x", ""); got.State != "active" || got.TierID != 6 || got.Limit != 5 {
		t.Errorf("manual sparkling: %+v", got)
	}
	if got := giver(t, p, "ub", "mb@x", ""); got.State != "none" || got.TierID != 1 || got.Limit != 0 || got.Links == nil || len(got.Links) != 0 {
		t.Errorf("manual bronze: %+v", got)
	}
}

func TestPassGiverLinks(t *testing.T) {
	if n := time.Now().UTC(); n.Day() == 1 && n.Hour() == 0 && n.Minute() == 0 {
		t.Skip("first minute of a UTC month")
	}
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	seedPatron(t, db, "P2", "b@x", 2, 5, false)
	now := time.Now()
	for i := 0; i < 101; i++ {
		insertLink(t, db, "patreon:P1", "u1", now.Add(-time.Duration(i)*time.Minute))
	}
	r := giver(t, p, "u1", "a@x", "")
	if len(r.Links) != 100 {
		t.Fatalf("links=%d, want 100", len(r.Links))
	}
	for i := 1; i < len(r.Links); i++ {
		if r.Links[i].CreatedAt.After(r.Links[i-1].CreatedAt) {
			t.Fatalf("not newest first at %d", i)
		}
	}

	// states, on payer P2
	_, c0 := insertLink(t, db, "patreon:P2", "u2", now.Add(-10*time.Minute))  // active
	idR, _ := insertLink(t, db, "patreon:P2", "u2", now.Add(-20*time.Minute)) // redeemed
	idV, _ := insertLink(t, db, "patreon:P2", "u2", now.Add(-30*time.Minute)) // revoked
	idE, _ := insertLink(t, db, "patreon:P2", "u2", now.Add(-40*time.Minute)) // expired
	for _, q := range []string{
		`UPDATE pass.link SET redeemed_at = now(), recipient_fp = pass.fp('r@x'), pass_expires_at = now() + interval '14 days' WHERE link_id = ?0::uuid`,
		`UPDATE pass.link SET redeemed_at = now(), recipient_fp = pass.fp('v@x'), pass_expires_at = now() + interval '14 days', revoked_at = now() WHERE link_id = ?1::uuid`,
		`UPDATE pass.link SET expires_at = now() - interval '1 second' WHERE link_id = ?2::uuid`,
	} {
		if _, err := db.Exec(q, idR, idV, idE); err != nil {
			t.Fatal(err)
		}
	}
	r = giver(t, p, "u2", "b@x", "")
	want := map[string]string{idR: "redeemed", idV: "revoked", idE: "expired"}
	raw := map[string]bool{}
	for _, l := range r.Links {
		if l.LinkID == "" {
			t.Fatal("empty link_id")
		}
		if w, ok := want[l.LinkID]; ok {
			if l.State != w || l.Code != "" {
				t.Errorf("%s: state=%s code=%q want %s without code", l.LinkID, l.State, l.Code, w)
			}
			raw[l.LinkID] = true
		} else if l.State != "active" || l.Code != c0 || l.TierName != "silver" || l.Days != 14 || l.TierID != 2 {
			t.Errorf("active link: %+v", l)
		}
	}
	if len(raw) != 3 || len(r.Links) != 4 {
		t.Errorf("links: %d, matched %d", len(r.Links), len(raw))
	}
	_, out := passDo(t, p, "POST", "/pass/giver", `{"user_id":"u2","email":"b@x"}`)
	if n := strings.Count(string(out), `"code"`); n != 1 {
		t.Errorf("code keys in JSON: %d, want 1", n)
	}

	// Used: month boundary in UTC
	seedPatron(t, db, "P4", "d@x", 2, 5, false)
	ms := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	insertLink(t, db, "patreon:P4", "u4", ms.Add(-time.Minute))
	if u := giver(t, p, "u4", "d@x", "").Used; u != 0 {
		t.Errorf("used before month start: %d", u)
	}
	insertLink(t, db, "patreon:P4", "u4", time.Now())
	if u := giver(t, p, "u4", "d@x", "").Used; u != 1 {
		t.Errorf("used: %d, want 1", u)
	}
}

var passCodeRE = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func TestNewPassCode(t *testing.T) {
	a, err := newPassCode()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newPassCode()
	if !passCodeRE.MatchString(a) || !passCodeRE.MatchString(b) || a == b {
		t.Errorf("codes %q %q", a, b)
	}
}

// tryLink is goroutine-safe: it never touches t.
func tryLink(p *Pass, linkID, userID, email, pid string) (status int, ok bool, reason string, l passLink, err error) {
	body, _ := json.Marshal(passUserRequest{UserID: userID, Email: email, PatreonUserID: pid})
	web := &Web{handler: http.NewServeMux()}
	p.RegisterHandlers(web)
	rec := httptest.NewRecorder()
	web.handler.ServeHTTP(rec, httptest.NewRequest("PUT", "/pass/link/"+linkID, strings.NewReader(string(body))))
	if rec.Code != 200 {
		return rec.Code, false, "", l, nil
	}
	var r struct {
		OK     bool     `json:"ok"`
		Reason string   `json:"reason"`
		Link   passLink `json:"link"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		return 200, false, "", l, err
	}
	return 200, r.OK, r.Reason, r.Link, nil
}

// createLink issues a link through the handler; l is zero unless ok.
func createLink(t *testing.T, p *Pass, linkID, userID, email, pid string) (status int, ok bool, reason string, l passLink) {
	t.Helper()
	status, ok, reason, l, err := tryLink(p, linkID, userID, email, pid)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func newLinkID() string { return uuid.NewV4().String() }

// mustLink creates a fresh link and requires ok.
func mustLink(t *testing.T, p *Pass, userID, email string) passLink {
	t.Helper()
	st, ok, reason, l := createLink(t, p, newLinkID(), userID, email, "")
	if st != 200 || !ok {
		t.Fatalf("%s: %d ok=%v reason=%q", email, st, ok, reason)
	}
	return l
}

func wantRefusal(t *testing.T, p *Pass, userID, email, reason string) {
	t.Helper()
	st, ok, got, _ := createLink(t, p, newLinkID(), userID, email, "")
	if st != 200 || ok || got != reason {
		t.Errorf("%s: %d ok=%v reason=%q, want refusal %q", email, st, ok, got, reason)
	}
}

func TestPassCreateLink(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	id := newLinkID()
	st, ok, _, l := createLink(t, p, id, "u1", "a@x", "")
	if st != 200 || !ok || l.LinkID != id || l.State != "active" || !passCodeRE.MatchString(l.Code) ||
		l.TierID != 2 || l.TierName != "silver" || l.Days != 14 || !l.ExpiresAt.Equal(l.CreatedAt.Add(30*24*time.Hour)) {
		t.Fatalf("created: %d %v %+v", st, ok, l)
	}
	var row struct {
		PayerKey, UserID          string
		GiverTier, PassTier, Days int
	}
	if _, err := db.QueryOne(&row, `SELECT giver_payer_key AS payer_key, giver_user_id AS user_id, giver_tier_id AS giver_tier,
		pass_tier_id AS pass_tier, pass_days AS days FROM pass.link WHERE link_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if row.PayerKey != "patreon:P1" || row.UserID != "u1" || row.GiverTier != 2 || row.PassTier != 2 || row.Days != 14 {
		t.Errorf("row: %+v", row)
	}
	if st, _, _, _ := createLink(t, p, id, "u2", "a@x", ""); st != 400 {
		t.Errorf("other user, same id: %d, want 400", st)
	}
	if st, _, _, _ := createLink(t, p, "not-a-uuid", "u1", "a@x", ""); st != 400 {
		t.Errorf("bad uuid: %d, want 400", st)
	}
	if st, _ := passDo(t, p, "PUT", "/pass/link/"+newLinkID(), `{"user_id":"u1"}`); st != 400 {
		t.Errorf("no email: %d, want 400", st)
	}

	seedPatron(t, db, "PB", "b@x", 1, 2, false)
	wantRefusal(t, p, "ub", "b@x", "not_paying")
	wantRefusal(t, p, "un", "nobody@x", "not_paying")
	gold := &Pass{db: db, cfg: PassConfig{Tier: "gold", Days: 14}, publish: func(UserUpdated) {}}
	if st, ok, reason, _ := createLink(t, gold, newLinkID(), "u1", "a@x", ""); st != 200 || ok || reason != "not_paying" {
		t.Errorf("silver payer, gold pass: %d %v %q", st, ok, reason)
	}
	for _, tier := range []string{"diamond", "free"} {
		bad := &Pass{db: db, cfg: PassConfig{Tier: tier, Days: 14}}
		bid := newLinkID()
		if st, _, _, _ := createLink(t, bad, bid, "u1", "a@x", ""); st != 503 {
			t.Errorf("PASS_TIER=%s: %d, want 503", tier, st)
		}
		var n int
		db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.link WHERE link_id = ?`, bid)
		if n != 0 {
			t.Errorf("PASS_TIER=%s left a row", tier)
		}
	}
}

func TestPassCreateLinkLimit(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	for i := 0; i < 3; i++ {
		mustLink(t, p, "u1", "a@x")
	}
	wantRefusal(t, p, "u1", "a@x", "limit")

	seedPatron(t, db, "P3", "gold@x", 3, 15, false)
	gold := &Pass{db: db, cfg: PassConfig{Tier: "silver", Days: 14}, publish: func(UserUpdated) {}}
	for i := 0; i < 5; i++ {
		mustLink(t, gold, "u3", "gold@x")
	}
	wantRefusal(t, gold, "u3", "gold@x", "limit")

	// the limit belongs to the payer, not to the account
	seedPatron(t, db, "P5", "e@x", 2, 5, false)
	mustLink(t, p, "u5", "e@x")
	mustLink(t, p, "u5", "e@x")
	st, ok, _, _ := createLink(t, p, newLinkID(), "u6", "other@x", "P5")
	if st != 200 || !ok {
		t.Fatalf("second account of the payer: %d %v", st, ok)
	}
	st, ok, reason, _ := createLink(t, p, newLinkID(), "u6", "other@x", "P5")
	if st != 200 || ok || reason != "limit" {
		t.Errorf("4th link of the payer: %d %v %q", st, ok, reason)
	}
}

// .invalid test givers give with their tier's limit, counted under their own tech: key.
func TestPassTechGiverLimited(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedManual(t, db, "gg@webtor.invalid", 3, nil)
	if got := giver(t, p, "ug", "gg@webtor.invalid", ""); got.State != "active" || got.TierID != 3 || got.Limit != 5 {
		t.Errorf("tech gold: %+v", got)
	}
	if _, out := passDo(t, p, "POST", "/pass/giver", `{"user_id":"ug","email":"gg@webtor.invalid"}`); strings.Contains(string(out), "unlimited") {
		t.Errorf("giver JSON carries unlimited: %s", out)
	}
	for i := 0; i < 5; i++ {
		mustLink(t, p, "ug", "gg@webtor.invalid")
	}
	wantRefusal(t, p, "ug", "gg@webtor.invalid", "limit")
	var keys []string
	if _, err := db.Query(&keys, `SELECT DISTINCT giver_payer_key FROM pass.link`); err != nil {
		t.Fatal(err)
	}
	if want := "tech:" + fpHex(t, db, "gg@webtor.invalid"); len(keys) != 1 || keys[0] != want {
		t.Errorf("payer keys %v, want [%s]", keys, want)
	}
	// a tier at or above the pass tier without a monthly limit gives nothing, test account or not
	if _, err := db.Exec(`INSERT INTO public.tier (tier_id, name) VALUES (4, 'platinum')`); err != nil {
		t.Fatal(err)
	}
	seedManual(t, db, "gp@webtor.invalid", 4, nil)
	if got := giver(t, p, "up", "gp@webtor.invalid", ""); got.State != "none" || got.Limit != 0 {
		t.Errorf("tech platinum: %+v", got)
	}
	wantRefusal(t, p, "up", "gp@webtor.invalid", "not_paying")
}

func TestPassCreateLinkManualLimit(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedManual(t, db, "ms@x", 2, nil)
	for i := 0; i < 3; i++ {
		mustLink(t, p, "us", "ms@x")
	}
	wantRefusal(t, p, "us", "ms@x", "limit")
	var keys []string
	if _, err := db.Query(&keys, `SELECT DISTINCT giver_payer_key FROM pass.link`); err != nil {
		t.Fatal(err)
	}
	if want := "manual:" + fpHex(t, db, "ms@x"); len(keys) != 1 || keys[0] != want {
		t.Errorf("payer keys %v, want [%s]", keys, want)
	}
}

func TestPassCreateLinkIdempotent(t *testing.T) { // Review Focus 1
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	ids := []string{newLinkID(), newLinkID(), newLinkID()}
	codes := map[string]string{}
	for _, id := range ids {
		st, ok, _, l := createLink(t, p, id, "u1", "a@x", "")
		if st != 200 || !ok {
			t.Fatalf("%d %v", st, ok)
		}
		codes[id] = l.Code
	}
	st, ok, reason, l := createLink(t, p, ids[0], "u1", "a@x", "")
	if st != 200 || !ok || reason != "" || l.Code != codes[ids[0]] {
		t.Errorf("repeat at the limit: %d %v %q %+v", st, ok, reason, l)
	}
	var n int
	db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.link`)
	if n != 3 {
		t.Errorf("rows=%d, want 3", n)
	}
	if _, err := db.Exec(`DELETE FROM patreon."member" WHERE user_id = 'P1'`); err != nil {
		t.Fatal(err)
	}
	st, ok, reason, l = createLink(t, p, ids[1], "u1", "a@x", "")
	if st != 200 || !ok || l.Code != codes[ids[1]] {
		t.Errorf("repeat on pause: %d %v %q %+v", st, ok, reason, l)
	}
}

func TestPassCreateLinkMonthUTC(t *testing.T) { // Review Focus 5
	if n := time.Now().UTC(); n.Day() == 1 && n.Hour() == 0 && n.Minute() == 0 {
		t.Skip("first minute of a UTC month")
	}
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	now := time.Now().UTC()
	ms := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		insertLink(t, db, "patreon:P1", "u1", ms.Add(-time.Minute))
	}
	for i := 0; i < 3; i++ {
		mustLink(t, p, "u1", "a@x")
	}
	wantRefusal(t, p, "u1", "a@x", "limit")
}

func TestPassCreateLinkKeepsIssuedTerms(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	seedPatron(t, db, "P3", "gold@x", 3, 15, false)
	id := newLinkID()
	if _, ok, _, _ := createLink(t, p, id, "u1", "a@x", ""); !ok {
		t.Fatal("not ok")
	}
	p2 := &Pass{db: db, cfg: PassConfig{Tier: "gold", Days: 7}, publish: func(UserUpdated) {}}
	_, ok, _, l := createLink(t, p2, id, "u1", "a@x", "")
	if !ok || l.Days != 14 || l.TierID != 2 || l.TierName != "silver" {
		t.Errorf("repeat under new settings: %v %+v", ok, l)
	}
	_, ok, _, l = createLink(t, p2, newLinkID(), "u3", "gold@x", "")
	if !ok || l.Days != 7 || l.TierID != 3 {
		t.Errorf("new link under new settings: %v %+v", ok, l)
	}
	var days, tier int
	db.QueryOne(pg.Scan(&days, &tier), `SELECT pass_days, pass_tier_id FROM pass.link WHERE giver_user_id = 'u3'`)
	if days != 7 || tier != 3 {
		t.Errorf("row: days=%d tier=%d", days, tier)
	}
}

func TestPassCreateLinkConcurrentLimit(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	var wg sync.WaitGroup
	res := make([]string, 4)
	for i := range res {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, ok, reason, _, err := tryLink(p, newLinkID(), "u1", "a@x", "")
			switch {
			case err != nil:
				res[i] = err.Error()
			case st == 200 && ok:
				res[i] = "ok"
			case st == 200:
				res[i] = reason
			default:
				res[i] = "status"
			}
		}(i)
	}
	wg.Wait()
	n := map[string]int{}
	for _, r := range res {
		n[r]++
	}
	if n["ok"] != 3 || n["limit"] != 1 {
		t.Errorf("results: %v, want 3 ok and 1 limit", n)
	}
}

type linkTry struct {
	st   int
	ok   bool
	l    passLink
	err  error
	user string
}

// racePut fires PUTs of one link_id at once.
// If hold is not nil it is called after the requests started, to release them (see holdPayerLock).
func racePut(p *Pass, id string, hold func(), users ...string) []linkTry {
	out := make([]linkTry, len(users))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, u := range users {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			<-start
			out[i].user = u
			out[i].st, out[i].ok, _, out[i].l, out[i].err = tryLink(p, id, u, "a@x", "")
		}(i, u)
	}
	close(start)
	if hold != nil {
		hold()
	}
	wg.Wait()
	return out
}

// A double submit at limit-1: both answers are the link, never "limit".
func TestPassCreateLinkConcurrentRepeat(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	mustLink(t, p, "u1", "a@x")
	mustLink(t, p, "u1", "a@x")
	id := newLinkID()
	// Hold the payer lock so that both requests pass the early existence check and queue on the lock.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(?, hashtext('patreon:P1'))`, passLockKey); err != nil {
		t.Fatal(err)
	}
	res := racePut(p, id, func() { time.Sleep(500 * time.Millisecond); tx.Commit() }, "u1", "u1")
	for _, r := range res {
		if r.err != nil || r.st != 200 || !r.ok || r.l.Code != res[0].l.Code || r.l.Code == "" {
			t.Errorf("repeat: %+v", r)
		}
	}
	var n int
	db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.link WHERE link_id = ?`, id)
	if n != 1 {
		t.Errorf("rows=%d, want 1", n)
	}
}

func TestPassCreateLinkConcurrentOtherUser(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	id := newLinkID()
	res := racePut(p, id, nil, "u1", "u2")
	n200, n400 := 0, 0
	for _, r := range res {
		switch {
		case r.err != nil:
			t.Error(r.err)
		case r.st == 200 && r.ok:
			n200++
		case r.st == 400:
			n400++
		default:
			t.Errorf("unexpected: %+v", r)
		}
	}
	if n200 != 1 || n400 != 1 {
		t.Errorf("200=%d 400=%d, want 1 and 1", n200, n400)
	}
}

func peek(t *testing.T, p *Pass, code, userID string) (status int, r passPeekResponse, reason string) {
	t.Helper()
	status, r, reason, _ = peekAs(t, p, passPeekRequest{Code: code, UserID: userID})
	return
}

func peekAs(t *testing.T, p *Pass, req passPeekRequest) (status int, r passPeekResponse, reason, raw string) {
	t.Helper()
	body, _ := json.Marshal(req)
	status, out := passDo(t, p, "POST", "/pass/peek", string(body))
	raw = string(out)
	if status != 200 {
		return
	}
	var refusal struct{ Reason string }
	if err := json.Unmarshal(out, &refusal); err != nil {
		t.Fatal(err)
	}
	reason = refusal.Reason
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	return
}

func TestPassPeek(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	l := mustLink(t, p, "u1", "a@x")
	st, r, _ := peek(t, p, l.Code, "")
	if st != 200 || !r.OK || r.State != "active" || r.TierID != 2 || r.TierName != "silver" || r.Days != 14 ||
		!r.ExpiresAt.Equal(l.ExpiresAt) || r.Mine || r.PassExpiresAt != nil {
		t.Fatalf("active: %d %+v", st, r)
	}
	if _, r, _ := peek(t, p, "  "+strings.ToLower(l.Code)+" ", ""); !r.OK || r.State != "active" {
		t.Errorf("lowercase: %+v", r)
	}
	if st, r, reason := peek(t, p, "AAAAAAAAAAAAAAAAAAAAAAAAAA", ""); st != 200 || r.OK || reason != "not_found" {
		t.Errorf("unknown: %d %+v %q", st, r, reason)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q, l.LinkID); err != nil {
			t.Fatal(err)
		}
	}
	state := func(user string) passPeekResponse {
		t.Helper()
		_, r, _ := peek(t, p, l.Code, user)
		if !r.OK {
			t.Fatalf("not ok: %+v", r)
		}
		return r
	}
	exec(`UPDATE pass.link SET revoked_at = now() WHERE link_id = ?`)
	if r := state(""); r.State != "revoked" {
		t.Errorf("revoked: %+v", r)
	}
	exec(`UPDATE pass.link SET revoked_at = NULL, expires_at = now() - interval '1 second' WHERE link_id = ?`)
	if r := state(""); r.State != "expired" {
		t.Errorf("expired: %+v", r)
	}
	exec(`UPDATE pass.link SET expires_at = now() + interval '1 day', redeemed_at = now(), recipient_user_id = 'u9',
		recipient_fp = convert_to('fp9', 'UTF8'), pass_expires_at = date_trunc('second', now() + interval '14 days') WHERE link_id = ?`)
	var stored time.Time
	db.QueryOne(pg.Scan(&stored), `SELECT pass_expires_at FROM pass.link WHERE link_id = ?`, l.LinkID)
	if r := state("u8"); r.State != "redeemed" || r.Mine || r.PassExpiresAt != nil {
		t.Errorf("redeemed, other user: %+v", r)
	}
	if r := state(""); r.State != "redeemed" || r.Mine || r.PassExpiresAt != nil {
		t.Errorf("redeemed, anonymous: %+v", r)
	}
	if r := state("u9"); !r.Mine || r.PassExpiresAt == nil || !r.PassExpiresAt.Equal(stored) {
		t.Errorf("redeemed, recipient: %+v", r)
	}

	// the giver stopping payment is not revealed
	l = mustLink(t, p, "u1", "a@x")
	if _, err := db.Exec(`DELETE FROM patreon."member" WHERE user_id = 'P1'`); err != nil {
		t.Fatal(err)
	}
	if _, r, _ := peek(t, p, l.Code, ""); r.State != "active" {
		t.Errorf("giver stopped paying: %+v", r)
	}
	// the link's own terms, not the current settings
	p2 := &Pass{db: db, cfg: PassConfig{Tier: "gold", Days: 7}, publish: func(UserUpdated) {}}
	if _, r, _ := peek(t, p2, l.Code, ""); r.TierID != 2 || r.Days != 14 || r.TierName != "silver" {
		t.Errorf("under new settings: %+v", r)
	}
	exec(`UPDATE pass.link SET pass_tier_id = 7 WHERE link_id = ?`)
	if st, _, _ := peek(t, p, l.Code, ""); st != 503 {
		t.Errorf("unknown tier: %d, want 503", st)
	}
}

func TestPassEnding(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	from := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	to := from.Add(24 * time.Hour)
	redeem := func(who string, at time.Time, revoked bool) {
		t.Helper()
		_, code := insertLink(t, db, "patreon:PE", "ue", time.Now())
		if _, err := db.Exec(`UPDATE pass.link SET redeemed_at = now(), recipient_user_id = ?0, recipient_fp = convert_to(?0, 'UTF8'),
			pass_expires_at = ?1, revoked_at = CASE WHEN ?2 THEN now() END WHERE code = ?3`, who, at, revoked, code); err != nil {
			t.Fatal(err)
		}
	}
	redeem("before", from.Add(-time.Second), false)
	redeem("at-from", from, false)
	redeem("last", to.Add(-time.Second), false)
	redeem("at-to", to, false)
	redeem("revoked", from.Add(time.Hour), true)
	insertLink(t, db, "patreon:PE", "ue", time.Now())

	call := func(f, t2 time.Time) (string, passEndingResponse) {
		t.Helper()
		body, _ := json.Marshal(passEndingRequest{From: f, To: t2})
		st, out := passDo(t, p, "POST", "/pass/ending", string(body))
		if st != 200 {
			t.Fatalf("ending: %d %s", st, out)
		}
		var r passEndingResponse
		if err := json.Unmarshal(out, &r); err != nil {
			t.Fatal(err)
		}
		return string(out), r
	}
	_, r := call(from, to)
	want := []passEnding{{"at-from", from, "silver"}, {"last", to.Add(-time.Second), "silver"}}
	if len(r.Passes) != 2 || r.Passes[0].RecipientUserID != want[0].RecipientUserID || !r.Passes[0].PassExpiresAt.Equal(from) ||
		r.Passes[1].RecipientUserID != "last" || r.Passes[0].TierName != "silver" || r.Passes[1].TierName != "silver" {
		t.Errorf("passes: %+v, want %+v", r.Passes, want)
	}
	if raw, _ := call(to.Add(48*time.Hour), to.Add(72*time.Hour)); !strings.Contains(raw, `"passes":[]`) {
		t.Errorf("empty window: %s", raw)
	}
}

// Production's manual.member.tier_id may be integer: RETURN QUERY needs exact types, so the tier
// functions cast. The functions are plpgsql, so the column can change after they are created.
func TestPassTierFunctionsIntegerColumn(t *testing.T) {
	db := passTestDB(t)
	if _, err := db.Exec(`ALTER TABLE manual.member ALTER COLUMN tier_id TYPE integer`); err != nil {
		t.Fatal(err)
	}
	seedManual(t, db, "tech@x.invalid", 3, nil)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	seedCrypto(t, db, "c@x", 1, time.Now().Add(time.Hour), "finished")
	var g int
	if _, err := db.QueryOne(pg.Scan(&g), `SELECT tier_id FROM pass.giver_tier('tech@x.invalid', NULL)`); err != nil || g != 3 {
		t.Errorf("giver_tier: %d %v, want 3", g, err)
	}
	var n int
	if _, err := db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.paid_tier('a@x', NULL)`); err != nil || n != 1 {
		t.Errorf("paid_tier patron: %d %v", n, err)
	}
	if _, err := db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.paid_tier('c@x', NULL)`); err != nil || n != 1 {
		t.Errorf("paid_tier crypto: %d %v", n, err)
	}
}
