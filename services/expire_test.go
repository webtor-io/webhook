package services

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
)

var ctx = context.Background()

func ptr[T any](v T) *T { return &v }

// rec is a publish that always confirms and keeps what it was given.
func rec(got *[]UserUpdated) func(UserUpdated) error {
	return func(m UserUpdated) error {
		*got = append(*got, m)
		return nil
	}
}

// redeemed inserts a link redeemed by recipient whose term ends at passExpiresAt.
func redeemed(t *testing.T, db *pg.DB, recipient string, passExpiresAt time.Time, revokedAt *time.Time) (linkID string) {
	t.Helper()
	linkID, code := insertLink(t, db, "patreon:EX", "ux", time.Now())
	if _, err := db.Exec(`UPDATE pass.link SET redeemed_at = now(), recipient_user_id = ?0, recipient_fp = convert_to(?0, 'UTF8'),
		pass_expires_at = ?1, revoked_at = ?2 WHERE code = ?3`, recipient, passExpiresAt, revokedAt, code); err != nil {
		t.Fatal(err)
	}
	return linkID
}

func announcedLinks(t *testing.T, db *pg.DB) map[string]bool {
	t.Helper()
	var ids []string
	if _, err := db.Query(&ids, `SELECT link_id::text FROM pass.link WHERE end_announced_at IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// announcedFor: end_announced_for of the crypto row, nil when unset.
func announcedFor(t *testing.T, db *pg.DB, email string) *time.Time {
	t.Helper()
	var at *time.Time
	if _, err := db.QueryOne(pg.Scan(&at), `SELECT end_announced_for FROM billing.member WHERE email = ?`, email); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestExpireMembersAnnouncesEndedAndRevokedPassOnce(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	now := time.Now()
	ended := redeemed(t, db, "u-ended", now.Add(-5*time.Minute), nil)
	revoked := redeemed(t, db, "u-revoked", now.Add(10*24*time.Hour), ptr(now.Add(-5*time.Minute)))
	redeemed(t, db, "u-margin", now.Add(-time.Minute), nil) // inside the 2-minute margin
	redeemed(t, db, "u-margin-revoked", now.Add(10*24*time.Hour), ptr(now.Add(-time.Minute)))
	redeemed(t, db, "u-active", now.Add(24*time.Hour), nil)
	_, code := insertLink(t, db, "patreon:EX", "ux", now) // revoked before anyone redeemed it
	if _, err := db.Exec(`UPDATE pass.link SET revoked_at = now() - interval '5 minutes' WHERE code = ?`, code); err != nil {
		t.Fatal(err)
	}

	var got []UserUpdated
	p, c, err := expireMembers(ctx, db, rec(&got))
	if err != nil || p != 2 || c != 0 {
		t.Fatalf("run: passes %d, crypto %d, err %v; want 2, 0, nil", p, c, err)
	}
	want := map[string]bool{"u-ended": true, "u-revoked": true}
	for _, m := range got {
		if !want[m.UserID] || m != (UserUpdated{UserID: m.UserID, Source: "pass", Event: "pass.ended"}) {
			t.Errorf("unexpected event %+v", m)
		}
		delete(want, m.UserID)
	}
	if len(got) != 2 || len(want) != 0 {
		t.Errorf("events %+v, missing %v", got, want)
	}
	if a := announcedLinks(t, db); len(a) != 2 || !a[ended] || !a[revoked] {
		t.Errorf("marked %v, want exactly %s and %s", a, ended, revoked)
	}

	p, _, err = expireMembers(ctx, db, rec(&got))
	if err != nil || p != 0 || len(got) != 2 {
		t.Errorf("second run: passes %d, events %d, err %v; want 0, 2, nil", p, len(got), err)
	}
}

// Not a kill switch step (design 4.7), but the mechanism: any number of revoked links in one run.
func TestExpireMembersAnnouncesMassRevokeInOneRun(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	const n = 300
	for i := range n {
		redeemed(t, db, "u-mass-"+strconv.Itoa(i), time.Now().Add(10*24*time.Hour), nil)
	}
	if _, err := db.Exec(`UPDATE pass.link SET revoked_at = now() - interval '5 minutes'`); err != nil {
		t.Fatal(err)
	}

	var got []UserUpdated
	p, _, err := expireMembers(ctx, db, rec(&got))
	if err != nil || p != n || len(got) != n {
		t.Fatalf("run: passes %d, events %d, err %v; want %d", p, len(got), err, n)
	}
	ids := map[string]bool{}
	for _, m := range got {
		ids[m.UserID] = true
	}
	if len(ids) != n {
		t.Errorf("%d distinct recipients, want %d", len(ids), n)
	}
	var left int
	if _, err := db.QueryOne(pg.Scan(&left), `SELECT count(*) FROM pass.link WHERE end_announced_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d links left unmarked", left)
	}
}

func TestExpireMembersCryptoEndAnnouncedPerPeriod(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	seedCrypto(t, db, "a@example.com", 2, time.Now().Add(-5*time.Minute), "")
	run := func() (int, []UserUpdated) {
		t.Helper()
		var got []UserUpdated
		p, c, err := expireMembers(ctx, db, rec(&got))
		if err != nil || p != 0 {
			t.Fatalf("run: passes %d, err %v", p, err)
		}
		return c, got
	}
	set := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	c, got := run()
	if c != 1 || len(got) != 1 || got[0] != (UserUpdated{Email: "a@example.com", Source: "crypto", Event: "billing.expired"}) {
		t.Fatalf("first end: crypto %d, events %+v", c, got)
	}
	var match bool
	if _, err := db.QueryOne(pg.Scan(&match), `SELECT end_announced_for = expire_at FROM billing.member`); err != nil || !match {
		t.Errorf("end_announced_for must equal expire_at: %v %v", match, err)
	}
	if c, _ := run(); c != 0 {
		t.Errorf("same period again: crypto %d", c)
	}
	set(`UPDATE billing.member SET expire_at = now() - interval '3 minutes'`) // the next period ended
	if c, _ := run(); c != 1 {
		t.Errorf("next period ended: crypto %d, want 1", c)
	}
	set(`UPDATE billing.member SET expire_at = now() + interval '30 days'`)
	if c, _ := run(); c != 0 {
		t.Errorf("renewed: crypto %d", c)
	}
	seedCrypto(t, db, "b@example.com", 2, time.Now().Add(-time.Minute), "") // inside the margin
	if c, _ := run(); c != 0 {
		t.Errorf("inside the margin: crypto %d", c)
	}
}

func TestExpireMembersFirstRunAfterMigrationIsSilent(t *testing.T) {
	db := passTestDB(t)
	seedCrypto(t, db, "day@example.com", 2, time.Now().Add(-24*time.Hour), "")
	seedCrypto(t, db, "minute@example.com", 2, time.Now().Add(-time.Minute), "")
	seedCrypto(t, db, "future@example.com", 2, time.Now().Add(24*time.Hour), "")
	applySQL(t, db, "13_member_end_announced.tx.up.sql")

	var marked []string
	if _, err := db.Query(&marked, `SELECT email FROM billing.member WHERE end_announced_for = expire_at ORDER BY email`); err != nil {
		t.Fatal(err)
	}
	if len(marked) != 2 || marked[0] != "day@example.com" || marked[1] != "minute@example.com" {
		t.Errorf("marked by the migration: %v", marked)
	}
	if at := announcedFor(t, db, "future@example.com"); at != nil {
		t.Errorf("future row marked: %v", at)
	}
	var got []UserUpdated
	if _, c, err := expireMembers(ctx, db, rec(&got)); err != nil || c != 0 {
		t.Errorf("first run: crypto %d, events %+v, err %v", c, got, err)
	}
}

func TestExpireMembersMarksOnlyAfterAck(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	redeemed(t, db, "u-1", time.Now().Add(-5*time.Minute), nil)
	redeemed(t, db, "u-2", time.Now().Add(-5*time.Minute), nil)
	seedCrypto(t, db, "a@example.com", 2, time.Now().Add(-5*time.Minute), "")

	calls := 0
	noAck := func(UserUpdated) error {
		calls++
		return errors.New("no ack")
	}
	_, _, err := expireMembers(ctx, db, noAck)
	if err == nil || calls != 1 {
		t.Errorf("err %v, publish calls %d; want an error after 1 call", err, calls)
	}
	if a := announcedLinks(t, db); len(a) != 0 {
		t.Errorf("links marked without ack: %v", a)
	}
	if at := announcedFor(t, db, "a@example.com"); at != nil {
		t.Errorf("crypto marked without ack: %v", at)
	}

	// the crypto row alone: its publish fails too
	if _, err := db.Exec(`DELETE FROM pass.link`); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if _, _, err := expireMembers(ctx, db, noAck); err == nil || calls != 1 {
		t.Errorf("crypto only: err %v, publish calls %d; want an error after 1 call", err, calls)
	}
	if at := announcedFor(t, db, "a@example.com"); at != nil {
		t.Errorf("crypto marked without ack: %v", at)
	}
}

func TestExpireMembersRenewalDuringRunIsNotSwallowed(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	seedCrypto(t, db, "a@example.com", 2, time.Now().Add(-5*time.Minute), "")

	_, c, err := expireMembers(ctx, db, func(UserUpdated) error {
		// the renewal arrives between the read and the mark
		_, err := db.Exec(`UPDATE billing.member SET expire_at = now() + interval '30 days'`)
		return err
	})
	if err != nil || c != 1 {
		t.Fatalf("run: crypto %d, err %v", c, err)
	}
	if at := announcedFor(t, db, "a@example.com"); at != nil {
		t.Errorf("the old end's mark landed on the renewed period: %v", at)
	}
}

func TestExpireMembersWithoutNATSFails(t *testing.T) {
	db := passTestDB(t)
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	redeemed(t, db, "u-1", time.Now().Add(-5*time.Minute), nil)
	seedCrypto(t, db, "a@example.com", 2, time.Now().Add(-5*time.Minute), "")

	if _, _, err := ExpireMembers(ctx, db, nil); err == nil || !strings.Contains(err.Error(), "NATS") {
		t.Errorf("err %v, want one naming NATS", err)
	}
	if a := announcedLinks(t, db); len(a) != 0 {
		t.Errorf("links marked without NATS: %v", a)
	}
	if at := announcedFor(t, db, "a@example.com"); at != nil {
		t.Errorf("crypto marked without NATS: %v", at)
	}
}

// Every claims query reads billing.member: migration 13 gives up on a held lock
// instead of queueing those reads behind its ALTER (as migration 12 on tier).
func TestExpireMigration13LockTimeout(t *testing.T) {
	db := passTestDB(t)
	underLock := func(file string) {
		t.Helper()
		holder, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.Exec(`LOCK TABLE billing.member IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile("../migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		start := time.Now()
		err = db.RunInTransaction(tctx, func(tx *pg.Tx) error {
			_, err := tx.ExecContext(tctx, string(b))
			return err
		})
		var pe pg.Error
		if !errors.As(err, &pe) || pe.Field('C') != "55P03" {
			t.Fatalf("%s under a held lock: err=%v after %s, want lock_not_available (55P03)", file, err, time.Since(start).Round(time.Second))
		}
	}
	underLock("13_member_end_announced.tx.up.sql")
	applySQL(t, db, "13_member_end_announced.tx.up.sql")
	underLock("13_member_end_announced.tx.down.sql")
}
