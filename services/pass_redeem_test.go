package services

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pg/pg/v10"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestUserUpdatedJSON(t *testing.T) {
	b, _ := json.Marshal(UserUpdated{Email: "a@x", Source: "patreon", Event: "members:create"})
	if string(b) != `{"email":"a@x","source":"patreon","event":"members:create"}` {
		t.Errorf("patreon: %s", b)
	}
	exp := time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)
	b, _ = json.Marshal(UserUpdated{Email: "f@x", Source: "pass", Event: "pass.redeemed", UserID: "u2", PassExpiresAt: &exp, TierName: "silver"})
	want := `{"email":"f@x","source":"pass","event":"pass.redeemed","user_id":"u2","pass_expires_at":"2027-01-12T00:00:00Z","tier_name":"silver"}`
	if string(b) != want {
		t.Errorf("pass: %s", b)
	}
}

// tryRedeem is goroutine-safe: it never touches t.
func tryRedeem(p *Pass, r passRedeemRequest) (status int, resp passRedeemResponse, reason string, err error) {
	body, _ := json.Marshal(r)
	web := &Web{handler: http.NewServeMux()}
	p.RegisterHandlers(web)
	rec := httptest.NewRecorder()
	web.handler.ServeHTTP(rec, httptest.NewRequest("POST", "/pass/redeem", strings.NewReader(string(body))))
	status, out := rec.Code, rec.Body.Bytes()
	if status != 200 {
		return status, resp, "", nil
	}
	var refusal struct{ Reason string }
	if err = json.Unmarshal(out, &refusal); err != nil {
		return
	}
	err = json.Unmarshal(out, &resp)
	return status, resp, refusal.Reason, err
}

func redeem(t *testing.T, p *Pass, r passRedeemRequest) (status int, resp passRedeemResponse, reason string) {
	t.Helper()
	status, resp, reason, err := tryRedeem(p, r)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func redeemReq(code, uid, email string) passRedeemRequest {
	return passRedeemRequest{Code: code, UserID: uid, Email: email, AccountFirstSeenAt: time.Now()}
}

func wantRedeemRefusal(t *testing.T, p *Pass, r passRedeemRequest, reason string) {
	t.Helper()
	st, resp, got := redeem(t, p, r)
	if st != 200 || resp.OK || got != reason {
		t.Errorf("%s/%s: %d ok=%v reason=%q, want refusal %q", r.UserID, r.Email, st, resp.OK, got, reason)
	}
}

func redeemedCount(db *pg.DB, code string) (n int, err error) {
	_, err = db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM pass.link WHERE code = ? AND redeemed_at IS NOT NULL`, code)
	return
}

func TestPassRedeem(t *testing.T) {
	p, db, ev := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	l := mustLink(t, p, "u1", "a@x")
	// after the commit: the redeemed row is visible to another connection when publish runs
	var seen []int
	p.publish = func(m UserUpdated) {
		n, err := redeemedCount(db, l.Code)
		if err != nil {
			t.Error(err)
		}
		seen = append(seen, n)
		ev.add(m)
	}
	st, r, reason := redeem(t, p, redeemReq(l.Code, "u2", "f@x"))
	if st != 200 || !r.OK || reason != "" || r.TierID != 2 || r.TierName != "silver" || r.Days != 14 {
		t.Fatalf("redeem: %d %+v %q", st, r, reason)
	}
	now := time.Now()
	if r.PassExpiresAt.Before(now.Add(14*24*time.Hour-time.Minute)) || r.PassExpiresAt.After(now.Add(14*24*time.Hour+time.Minute)) {
		t.Errorf("pass_expires_at %v", r.PassExpiresAt)
	}
	var row struct {
		Redeemed  bool
		Recipient string
		FP        string
		Exp       time.Time
	}
	if _, err := db.QueryOne(&row, `SELECT redeemed_at IS NOT NULL AS redeemed, recipient_user_id AS recipient,
		encode(recipient_fp, 'hex') AS fp, pass_expires_at AS exp FROM pass.link WHERE code = ?`, l.Code); err != nil {
		t.Fatal(err)
	}
	if !row.Redeemed || row.Recipient != "u2" || row.FP != fpHex(t, db, "f@x") || !row.Exp.Equal(r.PassExpiresAt) {
		t.Errorf("row: %+v", row)
	}
	wantEv := UserUpdated{Email: "f@x", Source: "pass", Event: "pass.redeemed", UserID: "u2", PassExpiresAt: &r.PassExpiresAt, TierName: "silver"}
	ev.mu.Lock()
	if len(ev.got) != 1 || ev.got[0].Email != wantEv.Email || ev.got[0].Source != "pass" || ev.got[0].Event != "pass.redeemed" ||
		ev.got[0].UserID != "u2" || ev.got[0].TierName != "silver" || ev.got[0].PassExpiresAt == nil || !ev.got[0].PassExpiresAt.Equal(r.PassExpiresAt) {
		t.Errorf("events: %+v", ev.got)
	}
	ev.mu.Unlock()
	if len(seen) != 1 || seen[0] != 1 {
		t.Errorf("redeemed rows visible at publish: %v, want [1]", seen)
	}
	// check 0: the same user again — same answer, no new event
	st, r2, _ := redeem(t, p, redeemReq(l.Code, "u2", "f@x"))
	if st != 200 || !r2.OK || !r2.PassExpiresAt.Equal(r.PassExpiresAt) || r2.TierName != "silver" || r2.Days != 14 {
		t.Errorf("repeat: %d %+v", st, r2)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u3", "g@x"), "used")
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if len(ev.got) != 1 {
		t.Errorf("events after repeat and used: %d, want 1", len(ev.got))
	}
}

func TestPassRedeemRefusals(t *testing.T) {
	p, db, ev := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 3, 5, false) // gold: five links a month
	wantRedeemRefusal(t, p, redeemReq("NOSUCHCODE", "u2", "f@x"), "not_found")

	l := mustLink(t, p, "u1", "a@x")
	notRedeemed := func(code string) {
		t.Helper()
		if n, err := redeemedCount(db, code); err != nil || n != 0 {
			t.Errorf("redeemed rows %d err %v, want 0", n, err)
		}
	}
	// revoked
	if _, err := db.Exec(`UPDATE pass.link SET revoked_at = now() WHERE code = ?`, l.Code); err != nil {
		t.Fatal(err)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u2", "f@x"), "not_found")
	notRedeemed(l.Code)

	// redeemed by u2, then revoked: check 0 does not apply
	l = mustLink(t, p, "u1", "a@x")
	if st, r, _ := redeem(t, p, redeemReq(l.Code, "u2", "f@x")); st != 200 || !r.OK {
		t.Fatalf("redeem: %d %+v", st, r)
	}
	if _, err := db.Exec(`UPDATE pass.link SET revoked_at = now() WHERE code = ?`, l.Code); err != nil {
		t.Fatal(err)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u2", "f@x"), "not_found")

	// expired by the database clock
	l = mustLink(t, p, "u1", "a@x")
	if _, err := db.Exec(`UPDATE pass.link SET expires_at = now() - interval '1 second' WHERE code = ?`, l.Code); err != nil {
		t.Fatal(err)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u2", "f@x"), "expired")
	notRedeemed(l.Code)

	// check 4: a gold link needs a gold payer
	seedPatron(t, db, "P3", "gold@x", 3, 10, false)
	pg3 := &Pass{db: db, cfg: PassConfig{Tier: "gold", Days: 14}, publish: ev.add}
	l = mustLink(t, pg3, "u3", "gold@x")
	if _, err := db.Exec(`UPDATE patreon."member" SET tier_id = 2 WHERE user_id = 'P3'`); err != nil {
		t.Fatal(err)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u2", "g4@x"), "giver_not_paying")
	notRedeemed(l.Code)
	if _, err := db.Exec(`DELETE FROM patreon."member" WHERE user_id = 'P3'`); err != nil {
		t.Fatal(err)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u2", "g4@x"), "giver_not_paying")

	// check 5: self — the giver's accounts are old, and self comes before not_new (check 6)
	l = mustLink(t, p, "u1", "a@x")
	for _, r := range []passRedeemRequest{
		redeemReq(l.Code, "u1", "other@x"),
		redeemReq(l.Code, "u9", "A@x"),
		{Code: l.Code, UserID: "u9", Email: "z@x", PatreonUserID: "P1"},
	} {
		r.AccountFirstSeenAt = time.Now().Add(-30 * 24 * time.Hour)
		wantRedeemRefusal(t, p, r, "self")
	}
	notRedeemed(l.Code)

	// unresolvable tier of the link: 503, not redeemed
	l = mustLink(t, p, "u1", "a@x")
	if _, err := db.Exec(`UPDATE pass.link SET pass_tier_id = 7 WHERE code = ?`, l.Code); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := redeem(t, p, redeemReq(l.Code, "u2", "f@x")); st != 503 {
		t.Errorf("missing tier: %d, want 503", st)
	}
	notRedeemed(l.Code)

	// 400
	good := redeemReq("X", "u2", "f@x")
	for name, mut := range map[string]func(*passRedeemRequest){
		"no first seen": func(r *passRedeemRequest) { r.AccountFirstSeenAt = time.Time{} },
		"no code":       func(r *passRedeemRequest) { r.Code = " " },
		"no user":       func(r *passRedeemRequest) { r.UserID = "" },
		"no email":      func(r *passRedeemRequest) { r.Email = "" },
	} {
		r := good
		mut(&r)
		if st, _, _ := redeem(t, p, r); st != 400 {
			t.Errorf("%s: %d, want 400", name, st)
		}
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if len(ev.got) != 1 { // only the one from the revoked-after-redeem case
		t.Errorf("events: %d, want 1", len(ev.got))
	}
}

// check 4 for a manual giver: its manual.member row must still be active.
func TestPassRedeemManualGiver(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedManual(t, db, "mg@x", 3, nil)
	l := mustLink(t, p, "ug", "mg@x")
	wantRedeemRefusal(t, p, redeemReq(l.Code, "ug2", "mg@x"), "self") // another account on the giver's email
	if st, r, reason := redeem(t, p, redeemReq(l.Code, "u2", "f@x")); st != 200 || !r.OK {
		t.Fatalf("manual gold giver: %d %+v %q", st, r, reason)
	}
	l = mustLink(t, p, "ug", "mg@x")
	if _, err := db.Exec(`UPDATE manual.member SET expire_at = now() - interval '1 hour' WHERE email = 'mg@x'`); err != nil {
		t.Fatal(err)
	}
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u3", "f3@x"), "giver_not_paying")
	if n, err := redeemedCount(db, l.Code); err != nil || n != 0 {
		t.Errorf("redeemed rows %d err %v, want 0", n, err)
	}
}

func TestPassRedeemUsesLinkTerm(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	l := mustLink(t, p, "u1", "a@x")
	p2 := &Pass{db: db, cfg: PassConfig{Tier: "silver", Days: 7}, publish: func(UserUpdated) {}}
	st, r, _ := redeem(t, p2, redeemReq(l.Code, "u2", "f@x"))
	if st != 200 || !r.OK || r.Days != 14 || r.PassExpiresAt.Before(time.Now().Add(14*24*time.Hour-time.Minute)) {
		t.Errorf("%d %+v", st, r)
	}
}

type redeemTry struct {
	st     int
	resp   passRedeemResponse
	reason string
	err    error
}

// raceRedeem fires redeems at once while the test holds the row lock of the link.
func raceRedeem(t *testing.T, p *Pass, db *pg.DB, code string, users ...string) []redeemTry {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	if _, err := tx.Exec(`SELECT 1 FROM pass.link WHERE code = ? FOR UPDATE`, code); err != nil {
		t.Fatal(err)
	}
	out := make([]redeemTry, len(users))
	var wg sync.WaitGroup
	for i, u := range users {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			out[i].st, out[i].resp, out[i].reason, out[i].err = tryRedeem(p, redeemReq(code, u, u+"@f.x"))
		}(i, u)
	}
	time.Sleep(500 * time.Millisecond) // both requests are queued on the row lock
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	return out
}

func TestPassRedeemConcurrent(t *testing.T) {
	p, db, ev := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	l := mustLink(t, p, "u1", "a@x")
	nOK, nUsed := 0, 0
	for _, r := range raceRedeem(t, p, db, l.Code, "u2", "u3") {
		switch {
		case r.err != nil || r.st != 200:
			t.Errorf("%+v", r)
		case r.resp.OK:
			nOK++
		case r.reason == "used":
			nUsed++
		default:
			t.Errorf("%+v", r)
		}
	}
	if nOK != 1 || nUsed != 1 {
		t.Errorf("ok=%d used=%d, want 1 and 1", nOK, nUsed)
	}
	l = mustLink(t, p, "u1", "a@x")
	res := raceRedeem(t, p, db, l.Code, "u4", "u4")
	for _, r := range res {
		if r.err != nil || r.st != 200 || !r.resp.OK || !r.resp.PassExpiresAt.Equal(res[0].resp.PassExpiresAt) {
			t.Errorf("same user: %+v", r)
		}
	}
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if len(ev.got) != 2 {
		t.Errorf("events: %d, want 2 (one per link)", len(ev.got))
	}
}

func TestPublishUserUpdatedLogs(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	// nil NATS: the no-NATS path. The "published to nats" line uses the same logFields and needs a live NATS.
	publishUserUpdated(nil, UserUpdated{Email: "secret@f.x", Source: "pass", Event: "pass.redeemed", UserID: "u2"})
	if len(hook.AllEntries()) == 0 {
		t.Fatal("no log entry")
	}
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "secret@f.x") || e.Data["user_id"] != "u2" {
			t.Errorf("pass entry: %q %v", e.Message, e.Data)
		}
		for k, v := range e.Data {
			if k == "email" || strings.Contains(fmt.Sprint(v), "secret@f.x") {
				t.Errorf("pass entry carries the email in %q", k)
			}
		}
	}
	hook.Reset()
	publishUserUpdated(nil, UserUpdated{Email: "p@x", Source: "patreon", Event: "members:create"})
	if e := hook.LastEntry(); e == nil || e.Data["email"] != "p@x" {
		t.Errorf("patreon entry: %+v", e)
	}
}

// storeAttrs stores a Patreon message with data.attributes = attrsJSON; uid "" → no included user.
func storeAttrs(t *testing.T, db *pg.DB, uid, attrsJSON string) {
	t.Helper()
	payload := `{"data":{"attributes":` + attrsJSON + `}}`
	if uid != "" {
		payload = `{"data":{"attributes":` + attrsJSON + `},"included":[{"type":"user","id":"` + uid + `"}]}`
	}
	if _, err := db.Exec(`INSERT INTO patreon.message (message_id, payload, event) VALUES (gen_random_uuid(), ?, 'members:update')`, payload); err != nil {
		t.Fatal(err)
	}
}

func TestPassRedeemRecipientChecks(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	fresh := func(created time.Time) string { _, code := insertLink(t, db, "patreon:P1", "u1", created); return code }
	req := func(code, email string) passRedeemRequest { return redeemReq(code, "u5", email) }
	ok := func(r passRedeemRequest) {
		t.Helper()
		if st, resp, reason := redeem(t, p, r); st != 200 || !resp.OK {
			t.Errorf("%s: %d %+v %q, want ok", r.Email, st, resp, reason)
		}
	}
	// 6
	code := fresh(time.Now())
	r := req(code, "new@x")
	r.AccountFirstSeenAt = time.Now().Add(-7*24*time.Hour - time.Second)
	wantRedeemRefusal(t, p, r, "not_new")
	r.AccountFirstSeenAt = time.Now().Add(-6 * 24 * time.Hour)
	ok(r)
	// 7
	if st, resp, _ := redeem(t, p, redeemReq(fresh(time.Now()), "u8", " Dup@X ")); st != 200 || !resp.OK {
		t.Fatalf("first dup: %d %+v", st, resp)
	}
	wantRedeemRefusal(t, p, req(fresh(time.Now()), "dup@x"), "already_received")
	// 8
	storeAttrs(t, db, "", `{"email":"h1@x","is_free_trial":true}`)
	storeAttrs(t, db, "", `{"email":"H2@x","campaign_lifetime_support_cents":200}`)
	storeAttrs(t, db, "", `{"email":"h3@x","currently_entitled_amount_cents":500}`)
	storeAttrs(t, db, "P9", `{"email":"other@x","currently_entitled_amount_cents":500}`)
	storeAttrs(t, db, "", `{"email":"free@x","is_free_trial":false,"campaign_lifetime_support_cents":0,"currently_entitled_amount_cents":0}`)
	for _, e := range []string{"h1@x", "h2@x", " H3@x "} {
		wantRedeemRefusal(t, p, req(fresh(time.Now()), e), "patreon_history")
	}
	r = req(fresh(time.Now()), "h4@x")
	r.PatreonUserID = "P9"
	wantRedeemRefusal(t, p, r, "patreon_history")
	ok(req(fresh(time.Now()), "free@x"))
	// 9
	seedManual(t, db, "man@x", 2, nil)
	seedManual(t, db, "mb@x", 1, nil)
	seedCrypto(t, db, "cb@x", 1, time.Now().Add(10*24*time.Hour), "finished")
	wantRedeemRefusal(t, p, req(fresh(time.Now()), "man@x"), "has_tier")
	wantRedeemRefusal(t, p, req(fresh(time.Now()), "cb@x"), "has_tier")
	ok(req(fresh(time.Now()), "mb@x"))
	seedPatron(t, db, "P3", "gold@x", 3, 10, false)
	pgold := &Pass{db: db, cfg: PassConfig{Tier: "gold", Days: 14}, publish: func(UserUpdated) {}}
	gl := mustLink(t, pgold, "u3", "gold@x")
	seedManual(t, db, "ms@x", 2, nil)
	ok(req(gl.Code, "ms@x")) // p activates with PASS_TIER silver; the link's own tier is gold
	// order: the first refusal wins
	seedManual(t, db, "both@x", 2, nil)
	r = req(fresh(time.Now()), "both@x")
	r.AccountFirstSeenAt = time.Now().Add(-30 * 24 * time.Hour)
	wantRedeemRefusal(t, p, r, "not_new")
}

// Peek answers the visitor's refusal before the button: checks 5–9, never check 4.
func TestPassPeekRefusal(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	fresh := func() string { _, code := insertLink(t, db, "patreon:P1", "u1", time.Now()); return code }
	visitor := func(code, uid, email string) passPeekRequest {
		return passPeekRequest{Code: code, UserID: uid, Email: email, AccountFirstSeenAt: time.Now()}
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	want := func(why string, r passPeekRequest, refusal string) {
		t.Helper()
		st, resp, reason, raw := peekAs(t, p, r)
		if st != 200 || !resp.OK || reason != "" || resp.Refusal != refusal || (refusal == "" && strings.Contains(raw, "refusal")) {
			t.Errorf("%s: %d %s, want refusal %q", why, st, raw, refusal)
		}
	}
	code := fresh()
	want("a new visitor", visitor(code, "u5", "new@x"), "")
	// 5: the giver's accounts are old, and self comes before not_new (check 6)
	giverVisitor := func(uid, email, pid string) passPeekRequest {
		r := visitor(code, uid, email)
		r.PatreonUserID, r.AccountFirstSeenAt = pid, old
		return r
	}
	want("the giver's account", giverVisitor("u1", "other@x", ""), "self")
	want("the giver's payer by email", giverVisitor("u9", " A@x", ""), "self")
	want("the giver's payer by Patreon id", giverVisitor("u9", "z@x", "P1"), "self")
	// 6
	r := visitor(code, "u5", "new@x")
	r.AccountFirstSeenAt = old
	want("not new", r, "not_new")
	// 7
	if st, resp, reason := redeem(t, p, redeemReq(fresh(), "u6", "dup@x")); st != 200 || !resp.OK {
		t.Fatalf("redeem dup: %d %+v %q", st, resp, reason)
	}
	want("one pass per email", visitor(code, "u7", " Dup@X"), "already_received")
	// 8
	storeAttrs(t, db, "", `{"email":"h1@x","is_free_trial":true}`)
	want("patreon history", visitor(code, "u7", "h1@x"), "patreon_history")
	// 9
	seedManual(t, db, "man@x", 2, nil)
	want("holds a tier", visitor(code, "u8", "man@x"), "has_tier")

	// only with user_id, email and first-seen; each base below would be refused
	base := visitor(code, "u1", "a@x")
	base.AccountFirstSeenAt = old
	for name, mut := range map[string]func(*passPeekRequest){
		"no first seen": func(r *passPeekRequest) { r.AccountFirstSeenAt = time.Time{} },
		"no user":       func(r *passPeekRequest) { r.UserID = "" },
		"no email":      func(r *passPeekRequest) { r.Email = "" },
	} {
		r := base
		mut(&r)
		want(name, r, "")
	}
	// only on an active link
	for _, q := range []string{
		`UPDATE pass.link SET redeemed_at = now(), recipient_user_id = 'u3', recipient_fp = pass.fp('r3@x'), pass_expires_at = now() + interval '14 days' WHERE code = ?`,
		`UPDATE pass.link SET expires_at = now() - interval '1 second' WHERE code = ?`,
		`UPDATE pass.link SET revoked_at = now() WHERE code = ?`,
	} {
		c := fresh()
		if _, err := db.Exec(q, c); err != nil {
			t.Fatal(err)
		}
		r := base
		r.Code = c
		st, resp, _, raw := peekAs(t, p, r)
		if st != 200 || resp.State == "active" || strings.Contains(raw, "refusal") {
			t.Errorf("%s: %d %s, want no refusal", q, st, raw)
		}
	}
	// check 4 is never answered: a giver who stopped paying is not revealed
	seedPatron(t, db, "P2", "b@x", 2, 5, false)
	_, c2 := insertLink(t, db, "patreon:P2", "u2", time.Now())
	if _, err := db.Exec(`DELETE FROM patreon."member" WHERE user_id = 'P2'`); err != nil {
		t.Fatal(err)
	}
	want("giver not paying, third party", visitor(c2, "u5", "new@x"), "")
	want("giver not paying, the giver", visitor(c2, "u2", "b@x"), "self")
	wantRedeemRefusal(t, p, redeemReq(c2, "u5", "new@x"), "giver_not_paying")
	wantRedeemRefusal(t, p, redeemReq(c2, "u2", "b@x"), "giver_not_paying") // redeem: check 4 before 5
}

// A failed refusal query is a 500 from peek, never a refusal: recipientRefusal gives a code only without an error.
// A DB error in the visitor checks drops the refusal, never the page.
func TestPassPeekRefusalDBError(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	_, code := insertLink(t, db, "patreon:P1", "u1", time.Now())
	// check 7 reads pass.link.recipient_fp; passTestDB rebuilds schema pass for every test
	if _, err := db.Exec(`ALTER TABLE pass.link RENAME COLUMN recipient_fp TO recipient_fp_x`); err != nil {
		t.Fatal(err)
	}
	req := passPeekRequest{Code: code, UserID: "u5", Email: "new@x", AccountFirstSeenAt: time.Now()}
	// The refusal is advisory: redeem checks again. A failed check is no reason to
	// turn the page into "unavailable", so peek answers as if no visitor were given.
	if st, _, _, raw := peekAs(t, p, req); st != 200 || strings.Contains(raw, "refusal") || !strings.Contains(raw, `"state":"active"`) {
		t.Errorf("peek: %d %s, want 200, state active, no refusal", st, raw)
	}
	row := passRedeemRow{GiverUserID: "u1", GiverPayerKey: "patreon:P1", PassTierID: 2, CreatedAt: time.Now()}
	if got, err := recipientRefusal(context.Background(), db, row, passRedeemRequest(req)); err == nil || got != "" {
		t.Errorf("recipientRefusal = %q, %v; want \"\" and an error", got, err)
	}
}

func TestPassRedeemSameEmailRace(t *testing.T) {
	p, db, _ := newTestPass(t, testPassCfg)
	seedPatron(t, db, "P1", "a@x", 2, 5, false)
	// Deterministic: a pending activation of another link on the same email, uncommitted.
	// Check 7 cannot see it; the UPDATE waits on the unique index and hits 23505 when it commits.
	_, a := insertLink(t, db, "patreon:P1", "u1", time.Now())
	_, b := insertLink(t, db, "patreon:P1", "u1", time.Now())
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	if _, err := tx.Exec(`UPDATE pass.link SET redeemed_at = now(), recipient_user_id = 'u6', recipient_fp = pass.fp('Race@x'),
		pass_expires_at = now() + interval '14 days' WHERE code = ?`, a); err != nil {
		t.Fatal(err)
	}
	var got redeemTry
	done := make(chan struct{})
	go func() {
		defer close(done)
		got.st, got.resp, got.reason, got.err = tryRedeem(p, redeemReq(b, "u7", "race@x "))
	}()
	time.Sleep(500 * time.Millisecond) // the redeem is past check 7 and waits on the index
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if got.err != nil || got.st != 200 || got.resp.OK || got.reason != "already_received" {
		t.Errorf("pending same email: %+v", got)
	}
	if n, err := redeemedCount(db, b); err != nil || n != 0 {
		t.Errorf("loser redeemed rows %d err %v", n, err)
	}
	// Plain race, 20 rounds: one ok, one already_received, never a 500.
	for i := 0; i < 20; i++ {
		x, y := mustLinkRaw(t, db), mustLinkRaw(t, db)
		var res [2]redeemTry
		var wg sync.WaitGroup
		reqs := []passRedeemRequest{redeemReq(x, "u6", fmt.Sprintf("Race%d@x", i)), redeemReq(y, "u7", fmt.Sprintf("race%d@x ", i))}
		for j := range reqs {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				res[j].st, res[j].resp, res[j].reason, res[j].err = tryRedeem(p, reqs[j])
			}(j)
		}
		wg.Wait()
		nOK, nDup := 0, 0
		for _, r := range res {
			switch {
			case r.err != nil || r.st != 200:
				t.Errorf("round %d: %+v", i, r)
			case r.resp.OK:
				nOK++
			case r.reason == "already_received":
				nDup++
			default:
				t.Errorf("round %d: %+v", i, r)
			}
		}
		if nOK != 1 || nDup != 1 {
			t.Errorf("round %d: ok=%d dup=%d", i, nOK, nDup)
		}
	}
}

func mustLinkRaw(t *testing.T, db *pg.DB) string {
	t.Helper()
	_, code := insertLink(t, db, "patreon:P1", "u1", time.Now())
	return code
}
