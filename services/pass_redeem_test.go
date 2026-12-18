package services

import (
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

	// check 5: self
	l = mustLink(t, p, "u1", "a@x")
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u1", "other@x"), "self")
	wantRedeemRefusal(t, p, redeemReq(l.Code, "u9", "A@x"), "self")
	r := redeemReq(l.Code, "u9", "z@x")
	r.PatreonUserID = "P1"
	wantRedeemRefusal(t, p, r, "self")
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
