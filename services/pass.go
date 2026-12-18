package services

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/go-pg/pg/v10/orm"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
)

const (
	passTierFlag      = "pass-tier"
	passDaysFlag      = "pass-days"
	passMaxActiveFlag = "pass-max-active"
)

// PassConfig holds Friends Pass settings. Passes are on only when Tier is set.
type PassConfig struct {
	Tier      string // PASS_TIER: lower + TrimSpace; "" = Friends Pass is not configured
	Days      int    // PASS_DAYS: 1…365
	MaxActive int    // PASS_MAX_ACTIVE: 0 = no ceiling
}

func (c PassConfig) Enabled() bool { return c.Tier != "" }

func RegisterPassFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{Name: passTierFlag, Usage: "Friends Pass tier; empty disables passes", EnvVar: "PASS_TIER", Value: ""},
		cli.IntFlag{Name: passDaysFlag, Usage: "Friends Pass term in days (1-365)", EnvVar: "PASS_DAYS", Value: 0},
		cli.IntFlag{Name: passMaxActiveFlag, Usage: "Friends Pass ceiling of active passes, 0 = none", EnvVar: "PASS_MAX_ACTIVE", Value: 0},
	)
}

func NewPassConfig(c *cli.Context) (PassConfig, error) {
	return newPassConfig(c.String(passTierFlag), c.Int(passDaysFlag), c.Int(passMaxActiveFlag))
}

func newPassConfig(tier string, days, maxActive int) (PassConfig, error) {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if tier == "" {
		return PassConfig{}, nil
	}
	if days < 1 || days > 365 {
		return PassConfig{}, errors.Errorf("PASS_DAYS=%d is outside 1…365 while PASS_TIER is set", days)
	}
	if maxActive < 0 {
		return PassConfig{}, errors.Errorf("PASS_MAX_ACTIVE=%d must be 0 (no ceiling) or more", maxActive)
	}
	return PassConfig{Tier: tier, Days: days, MaxActive: maxActive}, nil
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

// passMonthlyLimit: links per UTC month by the giver's tier name.
func passMonthlyLimit(tierName string) int {
	switch tierName {
	case "silver":
		return 3
	case "gold":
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
	State     string     `json:"state"`
	TierID    int        `json:"tier_id"`
	Limit     int        `json:"limit"`
	Unlimited bool       `json:"unlimited"`
	Used      int        `json:"used"`
	Links     []passLink `json:"links"`
}

const selectPassLinksSQL = `
	SELECT l.link_id::text AS link_id,
	       CASE WHEN l.revoked_at IS NULL AND l.redeemed_at IS NULL AND l.expires_at > now() THEN l.code ELSE '' END AS code,
	       CASE WHEN l.revoked_at IS NOT NULL THEN 'revoked'
	            WHEN l.redeemed_at IS NOT NULL THEN 'redeemed'
	            WHEN l.expires_at <= now() THEN 'expired'
	            ELSE 'active' END AS state,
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
	var g []struct {
		TierID    int
		PayerKey  string
		Unlimited bool
		Name      string
	}
	_, err = s.db.QueryContext(ctx, &g, `
		SELECT g.tier_id, g.payer_key, g.unlimited, COALESCE(t.name, '') AS name
		FROM pass.giver_tier(?, NULLIF(?, '')) g
		LEFT JOIN tier t ON t.tier_id = g.tier_id`, req.Email, req.PatreonUserID)
	if err != nil {
		log.WithError(err).WithField("user_id", req.UserID).Error("pass giver: giver tier")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	resp := passGiverResponse{State: "none"}
	where, args := "l.giver_user_id = ?", []any{req.UserID}
	active := false
	if len(g) > 0 {
		resp.TierID = g[0].TierID
		resp.Unlimited = g[0].Unlimited
		limit := passMonthlyLimit(g[0].Name)
		active = g[0].TierID >= passTier && (g[0].Unlimited || limit > 0)
		where, args = "l.giver_payer_key = ? OR l.giver_user_id = ?", []any{g[0].PayerKey, req.UserID}
		if active && !g[0].Unlimited {
			resp.Limit = limit
		}
		_, err = s.db.QueryOneContext(ctx, pg.Scan(&resp.Used), `
			SELECT count(*) FROM pass.link
			WHERE giver_payer_key = ? AND created_at >= date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`, g[0].PayerKey)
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
