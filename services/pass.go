package services

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/go-pg/pg/v10/orm"
	"github.com/pkg/errors"
	uuid "github.com/satori/go.uuid"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
)

const (
	passTierFlag = "pass-tier"
	passDaysFlag = "pass-days"
)

// PassConfig holds Friends Pass settings. Passes are on only when Tier is set.
type PassConfig struct {
	Tier string // PASS_TIER: lower + TrimSpace; "" = Friends Pass is not configured
	Days int    // PASS_DAYS: 1…365
}

func (c PassConfig) Enabled() bool { return c.Tier != "" }

func RegisterPassFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{Name: passTierFlag, Usage: "Friends Pass tier; empty disables passes", EnvVar: "PASS_TIER", Value: ""},
		cli.IntFlag{Name: passDaysFlag, Usage: "Friends Pass term in days (1-365)", EnvVar: "PASS_DAYS", Value: 0},
	)
}

func NewPassConfig(c *cli.Context) (PassConfig, error) {
	return newPassConfig(c.String(passTierFlag), c.Int(passDaysFlag))
}

func newPassConfig(tier string, days int) (PassConfig, error) {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if tier == "" {
		return PassConfig{}, nil
	}
	if days < 1 || days > 365 {
		return PassConfig{}, errors.Errorf("PASS_DAYS=%d is outside 1…365 while PASS_TIER is set", days)
	}
	return PassConfig{Tier: tier, Days: days}, nil
}

// passLockKey is the first key of every two-key pg_advisory_xact_lock taken by passes ("pass").
const passLockKey int32 = 0x70617373

// passLinksMax caps the links a giver response carries.
const passLinksMax = 100

var errPassTierUnknown = errors.New("PASS_TIER does not name a paid tier in table tier")

// Pass is the Friends Pass API consumed by web-ui. Like Invoice it has no auth:
// the ingress path whitelist is what keeps /pass/* off the internet.
type Pass struct {
	db      *pg.DB
	cfg     PassConfig
	publish func(UserUpdated)
}

func NewPass(db *cs.PG, nats *cs.NATS, cfg PassConfig) *Pass {
	if !cfg.Enabled() {
		log.Info("PASS_TIER is not set: Friends Pass is off — /pass/* answers 503 and /prices has no friends_pass")
	}
	return &Pass{db: db.Get(), cfg: cfg, publish: func(m UserUpdated) { publishUserUpdated(nats, m) }}
}

func (s *Pass) RegisterHandlers(web *Web) {
	web.RegisterProvider("POST /pass/giver", s.gate(s.handleGiver))
	web.RegisterProvider("PUT /pass/link/{link_id}", s.gate(s.handleLink))
	web.RegisterProvider("POST /pass/peek", s.gate(s.handlePeek))
	web.RegisterProvider("POST /pass/ending", s.gate(s.handleEnding))
	web.RegisterProvider("POST /pass/redeem", s.gate(s.handleRedeem))
}

func (s *Pass) gate(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.Enabled() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		h(w, r)
	}
}

// passTierID resolves a tier name; a missing row or the free tier (id 0) is errPassTierUnknown.
func passTierID(ctx context.Context, db orm.DB, name string) (int, error) {
	var id int
	_, err := db.QueryOneContext(ctx, pg.Scan(&id), `SELECT tier_id FROM tier WHERE name = ?`, name)
	if err == pg.ErrNoRows || (err == nil && id == 0) {
		return 0, errPassTierUnknown
	}
	return id, errors.Wrap(err, "failed to resolve pass tier")
}

// passMonthlyLimit: links per UTC month by the giver's tier name. sparkling is a
// manual-only tier above gold; it gives as gold.
func passMonthlyLimit(tierName string) int {
	switch tierName {
	case "silver":
		return 3
	case "gold", "sparkling":
		return 5
	}
	return 0
}

type passUserRequest struct {
	UserID        string `json:"user_id"`
	Email         string `json:"email"`
	PatreonUserID string `json:"patreon_user_id"`
}

type passLink struct {
	LinkID     string     `json:"link_id"`
	Code       string     `json:"code,omitempty"`
	State      string     `json:"state"`
	TierID     int        `json:"tier_id"`
	TierName   string     `json:"tier_name"`
	Days       int        `json:"days"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RedeemedAt *time.Time `json:"redeemed_at"`
}

type passGiverResponse struct {
	State  string     `json:"state"`
	TierID int        `json:"tier_id"`
	Limit  int        `json:"limit"`
	Used   int        `json:"used"`
	Links  []passLink `json:"links"`
}

// passStateSQL derives a link's state; shared by the giver's list and peek so they cannot drift.
const passStateSQL = `CASE WHEN l.revoked_at IS NOT NULL THEN 'revoked'
	            WHEN l.redeemed_at IS NOT NULL THEN 'redeemed'
	            WHEN l.expires_at <= now() THEN 'expired'
	            ELSE 'active' END`

const selectPassLinksSQL = `
	SELECT l.link_id::text AS link_id,
	       CASE WHEN (` + passStateSQL + `) = 'active' THEN l.code ELSE '' END AS code,
	       ` + passStateSQL + ` AS state,
	       l.pass_tier_id AS tier_id, COALESCE(t.name, '') AS tier_name, l.pass_days AS days,
	       l.created_at, l.expires_at, l.redeemed_at
	FROM pass.link l
	LEFT JOIN tier t ON t.tier_id = l.pass_tier_id
	WHERE `

// selectPassLinks returns the links matching where, newest first, at most passLinksMax; never nil.
func selectPassLinks(ctx context.Context, db orm.DB, where string, args ...any) ([]passLink, error) {
	links := []passLink{}
	_, err := db.QueryContext(ctx, &links, selectPassLinksSQL+"("+where+") ORDER BY l.created_at DESC, l.link_id LIMIT "+strconv.Itoa(passLinksMax), args...)
	if err != nil {
		return nil, errors.Wrap(err, "failed to select pass links")
	}
	return links, nil
}

// handleGiver reports whether the account may give passes, how many it has used this UTC month, and its links.
func (s *Pass) handleGiver(w http.ResponseWriter, r *http.Request) {
	var req passUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID == "" || req.Email == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	passTier, err := passTierID(ctx, s.db, s.cfg.Tier)
	if errors.Is(err, errPassTierUnknown) {
		log.WithError(err).WithField("pass_tier", s.cfg.Tier).Error("pass giver")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		log.WithError(err).Error("pass giver")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	g, err := passGiverRow(ctx, s.db, req.Email, req.PatreonUserID)
	if err != nil {
		log.WithError(err).WithField("user_id", req.UserID).Error("pass giver: giver tier")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	resp := passGiverResponse{State: "none"}
	where, args := "l.giver_user_id = ?", []any{req.UserID}
	active := false
	if g != nil {
		resp.TierID = g.TierID
		active = g.canGive(passTier)
		where, args = "l.giver_payer_key = ? OR l.giver_user_id = ?", []any{g.PayerKey, req.UserID}
		if active {
			resp.Limit = passMonthlyLimit(g.Name)
		}
		resp.Used, err = passUsed(ctx, s.db, g.PayerKey)
		if err != nil {
			log.WithError(err).WithField("user_id", req.UserID).Error("pass giver: used")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	resp.Links, err = selectPassLinks(ctx, s.db, where, args...)
	if err != nil {
		log.WithError(err).WithField("user_id", req.UserID).Error("pass giver")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if active {
		resp.State = "active"
	} else if len(resp.Links) > 0 {
		resp.State = "paused"
	}
	writeJSON(w, resp)
}

type passGiver struct {
	TierID   int
	PayerKey string
	Name     string
}

// canGive: the payer's tier reaches the pass tier and has a monthly allowance; .invalid test givers too.
func (g *passGiver) canGive(passTier int) bool {
	return g.TierID >= passTier && passMonthlyLimit(g.Name) > 0
}

// passGiverRow returns the giver (a payer or a manual holder) behind the email / Patreon id, or nil.
func passGiverRow(ctx context.Context, db orm.DB, email, patreonID string) (*passGiver, error) {
	var g []passGiver
	// ponytail: giver_tier's unlimited column is dead (test givers have their tier's limit) but kept,
	// so an image rollback restores the old rule alone; it goes with the next migration that replaces pass.giver_tier.
	_, err := db.QueryContext(ctx, &g, `
		SELECT g.tier_id, g.payer_key, COALESCE(t.name, '') AS name
		FROM pass.giver_tier(?, NULLIF(?, '')) g
		LEFT JOIN tier t ON t.tier_id = g.tier_id`, email, patreonID)
	if err != nil || len(g) == 0 {
		return nil, errors.Wrap(err, "failed to select giver tier")
	}
	return &g[0], nil
}

// passUsed counts the payer's links created this UTC month.
func passUsed(ctx context.Context, db orm.DB, payerKey string) (int, error) {
	var n int
	_, err := db.QueryOneContext(ctx, pg.Scan(&n), `
		SELECT count(*) FROM pass.link
		WHERE giver_payer_key = ? AND created_at >= date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`, payerKey)
	return n, errors.Wrap(err, "failed to count pass links")
}

// passRefusal is a rule refusal ("not_paying", "limit"); returned from a transaction it rolls it back.
type passRefusal string

func (r passRefusal) Error() string { return string(r) }

// writePassRefusal answers 200 {"ok":false,"reason":reason}.
func writePassRefusal(w http.ResponseWriter, reason string) {
	writeJSON(w, struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}{false, reason})
}

type passLinkResponse struct {
	OK   bool      `json:"ok"`
	Link *passLink `json:"link,omitempty"`
}

// newPassCode: 128 random bits as 26 base32 characters.
func newPassCode() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", errors.Wrap(err, "failed to generate pass code")
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b), nil
}

// handleLink issues a link idempotently: a repeat of link_id answers from the stored row, before any tier or limit check.
func (s *Pass) handleLink(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.FromString(r.PathValue("link_id"))
	var req passUserRequest
	if err != nil || json.NewDecoder(r.Body).Decode(&req) != nil || req.UserID == "" || req.Email == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	lf := log.WithField("link_id", id.String()).WithField("giver_user_id", req.UserID)
	fail := func(err error, msg string) {
		lf.WithError(err).Error(msg)
		w.WriteHeader(http.StatusInternalServerError)
	}
	// existing answers the repeat; it returns true once a response was written.
	existing := func() (done bool) {
		var owner []string
		if _, err := s.db.QueryContext(ctx, &owner, `SELECT giver_user_id FROM pass.link WHERE link_id = ?`, id.String()); err != nil {
			fail(err, "pass link: lookup")
			return true
		}
		if len(owner) == 0 {
			return false
		}
		if owner[0] != req.UserID {
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		s.writeLink(w, ctx, id.String(), lf)
		return true
	}
	if existing() {
		return
	}
	passTier, err := passTierID(ctx, s.db, s.cfg.Tier)
	if errors.Is(err, errPassTierUnknown) {
		lf.WithError(err).WithField("pass_tier", s.cfg.Tier).Error("pass link")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		fail(err, "pass link")
		return
	}
	g, err := passGiverRow(ctx, s.db, req.Email, req.PatreonUserID)
	if err != nil {
		fail(err, "pass link: giver tier")
		return
	}
	if g == nil || !g.canGive(passTier) {
		writePassRefusal(w, "not_paying")
		return
	}
	code, err := newPassCode()
	if err != nil {
		fail(err, "pass link")
		return
	}
	created := false
	err = s.db.RunInTransaction(ctx, func(tx *pg.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`, passLockKey, g.PayerKey); err != nil {
			return errors.Wrap(err, "failed to lock payer")
		}
		// A concurrent PUT of the same link_id may have inserted it while we waited for the lock: a repeat never gets "limit".
		var n int
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&n), `SELECT count(*) FROM pass.link WHERE link_id = ?`, id.String()); err != nil {
			return errors.Wrap(err, "failed to look up pass link")
		}
		if n > 0 {
			return nil
		}
		used, err := passUsed(ctx, tx, g.PayerKey)
		if err != nil {
			return err
		}
		if used >= passMonthlyLimit(g.Name) {
			return passRefusal("limit")
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO pass.link (link_id, code, giver_payer_key, giver_user_id, giver_tier_id, pass_tier_id, pass_days, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, now() + interval '30 days')
			ON CONFLICT (link_id) DO NOTHING`,
			id.String(), code, g.PayerKey, req.UserID, g.TierID, passTier, s.cfg.Days)
		if err != nil {
			return errors.Wrap(err, "failed to insert pass link")
		}
		created = res.RowsAffected() == 1
		return nil
	})
	var ref passRefusal
	if errors.As(err, &ref) {
		writePassRefusal(w, string(ref))
		return
	}
	if err != nil {
		fail(err, "pass link")
		return
	}
	// A concurrent PUT of the same link_id may have won the insert: re-check the owner.
	if created {
		lf.Info("pass link created")
	}
	if !existing() {
		fail(errors.New("pass link vanished"), "pass link")
	}
}

// writeLink answers 200 {"ok":true,"link":...} from the stored row.
func (s *Pass) writeLink(w http.ResponseWriter, ctx context.Context, id string, lf *log.Entry) {
	links, err := selectPassLinks(ctx, s.db, "l.link_id = ?", id)
	if err != nil || len(links) != 1 {
		lf.WithError(err).Error("pass link: select")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, passLinkResponse{OK: true, Link: &links[0]})
}

// passPeekRequest has redeem's fields; at peek all but code are optional.
type passPeekRequest passRedeemRequest

type passPeekResponse struct {
	OK            bool       `json:"ok"`
	State         string     `json:"state"`
	ExpiresAt     time.Time  `json:"expires_at"`
	TierID        int        `json:"tier_id"`
	TierName      string     `json:"tier_name"`
	Days          int        `json:"days"`
	Mine          bool       `json:"mine"`
	PassExpiresAt *time.Time `json:"pass_expires_at"`
	Refusal       string     `json:"refusal,omitempty"`
}

// normalizePassCode is shared by peek and redeem: codes are matched upper-case, without padding spaces.
func normalizePassCode(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// handlePeek reports a link's state and its own tier/term. It never reveals whether the giver still pays.
// For a signed-in visitor (user_id, email and account_first_seen_at all given) an active link also
// carries the refusal redeem would answer by checks 5–9; advisory, redeem checks again.
func (s *Pass) handlePeek(w http.ResponseWriter, r *http.Request) {
	var req passPeekRequest
	code := ""
	if json.NewDecoder(r.Body).Decode(&req) == nil {
		code = normalizePassCode(req.Code)
	}
	if code == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var rows []struct {
		State           string
		ExpiresAt       time.Time
		TierID          int
		TierName        *string
		Days            int
		RecipientUserID string
		PassExpiresAt   *time.Time
		GiverUserID     string
		GiverPayerKey   string
		CreatedAt       time.Time
	}
	_, err := s.db.QueryContext(r.Context(), &rows, `
		SELECT `+passStateSQL+` AS state, l.expires_at, l.pass_tier_id AS tier_id, t.name AS tier_name,
		       l.pass_days AS days, COALESCE(l.recipient_user_id, '') AS recipient_user_id, l.pass_expires_at,
		       l.giver_user_id, l.giver_payer_key, l.created_at
		FROM pass.link l
		LEFT JOIN tier t ON t.tier_id = l.pass_tier_id
		WHERE l.code = ?`, code)
	if err != nil {
		log.WithError(err).Error("pass peek")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if len(rows) == 0 {
		writePassRefusal(w, "not_found")
		return
	}
	l := rows[0]
	if l.TierName == nil {
		log.WithField("tier_id", l.TierID).Error("pass peek: link tier has no row in tier")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	resp := passPeekResponse{OK: true, State: l.State, ExpiresAt: l.ExpiresAt, TierID: l.TierID, TierName: *l.TierName, Days: l.Days}
	if l.State == "redeemed" && req.UserID != "" && l.RecipientUserID == req.UserID {
		resp.Mine = true
		resp.PassExpiresAt = l.PassExpiresAt
	}
	if l.State == "active" && req.UserID != "" && req.Email != "" && !req.AccountFirstSeenAt.IsZero() {
		row := passRedeemRow{GiverUserID: l.GiverUserID, GiverPayerKey: l.GiverPayerKey, PassTierID: l.TierID, CreatedAt: l.CreatedAt}
		resp.Refusal, err = recipientRefusal(r.Context(), s.db, row, passRedeemRequest(req))
		if err != nil {
			log.WithError(err).Error("pass peek: refusal")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, resp)
}

type passEndingRequest struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type passEndingResponse struct {
	Passes []passEnding `json:"passes"`
}

type passEnding struct {
	RecipientUserID string    `json:"recipient_user_id"`
	PassExpiresAt   time.Time `json:"pass_expires_at"`
	TierName        string    `json:"tier_name"`
}

// handleEnding lists redeemed, unrevoked passes whose term ends in [from, to).
func (s *Pass) handleEnding(w http.ResponseWriter, r *http.Request) {
	var req passEndingRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.From.IsZero() || !req.To.After(req.From) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	resp := passEndingResponse{Passes: []passEnding{}}
	_, err := s.db.QueryContext(r.Context(), &resp.Passes, `
		SELECT l.recipient_user_id, l.pass_expires_at, COALESCE(t.name, '') AS tier_name
		FROM pass.link l
		LEFT JOIN tier t ON t.tier_id = l.pass_tier_id
		WHERE l.redeemed_at IS NOT NULL AND l.revoked_at IS NULL AND l.pass_expires_at >= ? AND l.pass_expires_at < ?
		ORDER BY l.pass_expires_at, l.link_id`, req.From, req.To)
	if err != nil {
		log.WithError(err).Error("pass ending")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, resp)
}
