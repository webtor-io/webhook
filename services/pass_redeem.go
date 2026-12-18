package services

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

type passRedeemRequest struct {
	Code               string    `json:"code"`
	UserID             string    `json:"user_id"`
	Email              string    `json:"email"`
	PatreonUserID      string    `json:"patreon_user_id"`
	AccountFirstSeenAt time.Time `json:"account_first_seen_at"` // required, zero → 400 (§6.2 check 6)
}

type passRedeemResponse struct {
	OK            bool      `json:"ok"`
	PassExpiresAt time.Time `json:"pass_expires_at"`
	TierID        int       `json:"tier_id"`
	TierName      string    `json:"tier_name"`
	Days          int       `json:"days"`
}

// passRedeemRow is the link row held under FOR UPDATE OF l.
type passRedeemRow struct {
	LinkID, GiverPayerKey, GiverUserID   string
	PassTierID, PassDays                 int
	TierName                             *string // nil = no such row in tier
	CreatedAt                            time.Time
	Expired                              bool // expires_at <= now(), database clock
	RedeemedAt, PassExpiresAt, RevokedAt *time.Time
	RecipientUserID                      *string
}

const passNewPersonWindow = 7 * 24 * time.Hour

// recipientRefusal runs checks 6–10 in order; "" = passed.
func recipientRefusal(ctx context.Context, tx *pg.Tx, l passRedeemRow, req passRedeemRequest, maxActive int) (string, error) {
	// 6: a new person
	if !req.AccountFirstSeenAt.After(l.CreatedAt.Add(-passNewPersonWindow)) {
		return "not_new", nil
	}
	exists := func(what, q string, args ...interface{}) (bool, error) {
		var b bool
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&b), `SELECT EXISTS (`+q+`)`, args...); err != nil {
			return false, errors.Wrap(err, what)
		}
		return b, nil
	}
	// 7: one pass per email
	if b, err := exists("failed to check email uniqueness", `SELECT 1 FROM pass.link WHERE recipient_fp = pass.fp(?)`, req.Email); err != nil || b {
		return "already_received", err
	}
	// 8: Patreon history — a trial, lifetime support or an entitlement, ever
	const history = `((payload->'data'->'attributes'->>'is_free_trial') = 'true'
		OR coalesce((payload->'data'->'attributes'->>'campaign_lifetime_support_cents')::numeric, 0) > 0
		OR coalesce((payload->'data'->'attributes'->>'currently_entitled_amount_cents')::numeric, 0) > 0)`
	if b, err := exists("failed to check patreon history by email", `SELECT 1 FROM patreon.message
		WHERE lower(payload->'data'->'attributes'->>'email') = lower(btrim(?)) AND `+history, req.Email); err != nil || b {
		return "patreon_history", err
	}
	if req.PatreonUserID != "" {
		if b, err := exists("failed to check patreon history by id", `SELECT 1 FROM patreon.message
			WHERE patreon.message_user_id(payload) = ? AND `+history, req.PatreonUserID); err != nil || b {
			return "patreon_history", err
		}
	}
	// 9: already holds a tier — against the link's own tier, not the current settings
	if b, err := exists("failed to check paid tier", `SELECT 1 FROM pass.paid_tier(?, NULLIF(?, ''))`, req.Email, req.PatreonUserID); err != nil || b {
		return "has_tier", err
	}
	var held int
	if _, err := tx.QueryOneContext(ctx, pg.Scan(&held), `SELECT coalesce(max(tier_id), 0) FROM public.get_member_claims_by_email(?)`, req.Email); err != nil {
		return "", errors.Wrap(err, "failed to select tier by email")
	}
	if held < l.PassTierID && req.PatreonUserID != "" {
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&held), `SELECT coalesce(max(tier_id), 0) FROM public.get_member_claims_by_patreon_id(?)`, req.PatreonUserID); err != nil {
			return "", errors.Wrap(err, "failed to select tier by patreon id")
		}
	}
	if held >= l.PassTierID {
		return "has_tier", nil
	}
	// 10: the ceiling of active gifted passes
	if maxActive > 0 {
		// ponytail: global lock serialises redeems while a ceiling is set; per-shard counters if redeem rate ever matters
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, 0)`, passLockKey); err != nil {
			return "", errors.Wrap(err, "failed to lock the ceiling")
		}
		var n int
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&n), `SELECT count(*) FROM pass.link WHERE redeemed_at IS NOT NULL AND revoked_at IS NULL AND pass_expires_at > now()`); err != nil {
			return "", errors.Wrap(err, "failed to count active passes")
		}
		if n >= maxActive {
			return "capacity", nil
		}
	}
	return "", nil
}

var errPassTierMissing = errors.New("tier of the pass link is missing from table tier")

// handleRedeem activates a link for a user. Refusals roll the transaction back; the event goes out after the commit, once.
func (s *Pass) handleRedeem(w http.ResponseWriter, r *http.Request) {
	var req passRedeemRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	code := normalizePassCode(req.Code)
	if code == "" || req.UserID == "" || req.Email == "" || req.AccountFirstSeenAt.IsZero() {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	var row passRedeemRow
	var exp time.Time
	activated := false
	err := s.db.RunInTransaction(ctx, func(tx *pg.Tx) error {
		rows := []passRedeemRow{}
		_, err := tx.QueryContext(ctx, &rows, `
			SELECT l.link_id::text AS link_id, l.giver_payer_key, l.giver_user_id, l.pass_tier_id, l.pass_days,
			       t.name AS tier_name, l.created_at, l.expires_at <= now() AS expired,
			       l.redeemed_at, l.pass_expires_at, l.revoked_at, l.recipient_user_id
			FROM pass.link l
			LEFT JOIN tier t ON t.tier_id = l.pass_tier_id
			WHERE l.code = ?
			FOR UPDATE OF l`, code)
		if err != nil {
			return errors.Wrap(err, "failed to select pass link")
		}
		if len(rows) == 0 {
			return passRefusal("not_found")
		}
		row = rows[0]
		// 0: the same user already redeemed it — the stored answer, no event.
		if row.RevokedAt == nil && row.RedeemedAt != nil && row.RecipientUserID != nil && *row.RecipientUserID == req.UserID && row.PassExpiresAt != nil {
			if row.TierName == nil {
				return errPassTierMissing
			}
			exp = *row.PassExpiresAt
			return nil
		}
		// 1
		if row.RevokedAt != nil {
			return passRefusal("not_found")
		}
		if row.TierName == nil {
			return errPassTierMissing
		}
		// 2, 3
		if row.Expired {
			return passRefusal("expired")
		}
		if row.RedeemedAt != nil {
			return passRefusal("used")
		}
		// 4: the giver must still pay at least the tier of the link
		var paidTier int
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&paidTier), `SELECT pass.payer_paid_tier(?)`, row.GiverPayerKey); err != nil {
			return errors.Wrap(err, "failed to select giver tier")
		}
		if paidTier < row.PassTierID {
			return passRefusal("giver_not_paying")
		}
		// 5: the giver's own account or payer
		if req.UserID == row.GiverUserID {
			return passRefusal("self")
		}
		var keys []string
		if _, err := tx.QueryContext(ctx, &keys, `SELECT payer_key FROM pass.giver_tier(?, NULLIF(?, ''))`, req.Email, req.PatreonUserID); err != nil {
			return errors.Wrap(err, "failed to select recipient payer")
		}
		for _, k := range keys {
			if k == row.GiverPayerKey {
				return passRefusal("self")
			}
		}
		// 6–10
		code, err := recipientRefusal(ctx, tx, row, req, s.cfg.MaxActive)
		if err != nil {
			return err
		}
		if code != "" {
			return passRefusal(code)
		}
		// The term comes from the link, never from the current settings.
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&exp), `
			UPDATE pass.link
			SET redeemed_at = now(), recipient_user_id = ?, recipient_fp = pass.fp(?), pass_expires_at = now() + make_interval(days => pass_days)
			WHERE link_id = ? RETURNING pass_expires_at`, req.UserID, req.Email, row.LinkID); err != nil {
			// A concurrent redeem of another link on the same email committed first (check 7 cannot see it).
			var pe pg.Error
			if errors.As(err, &pe) && pe.Field('C') == "23505" && pe.Field('n') == "link_recipient_fp_uq" {
				return passRefusal("already_received")
			}
			return errors.Wrap(err, "failed to activate pass link")
		}
		activated = true
		return nil
	})
	lf := log.WithField("link_id", row.LinkID).WithField("user_id", req.UserID)
	var ref passRefusal
	switch {
	case errors.As(err, &ref):
		writePassRefusal(w, string(ref))
		return
	case errors.Is(err, errPassTierMissing):
		lf.WithError(err).Error("pass redeem")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case err != nil:
		lf.WithError(err).Error("pass redeem")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if activated {
		s.publish(UserUpdated{Email: req.Email, Source: "pass", Event: "pass.redeemed", UserID: req.UserID, PassExpiresAt: &exp, TierName: *row.TierName})
		lf.Info("pass redeemed")
	}
	writeJSON(w, passRedeemResponse{OK: true, PassExpiresAt: exp, TierID: row.PassTierID, TierName: *row.TierName, Days: row.PassDays})
}
