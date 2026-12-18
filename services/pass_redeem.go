package services

import (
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
		// The term comes from the link, never from the current settings.
		if _, err := tx.QueryOneContext(ctx, pg.Scan(&exp), `
			UPDATE pass.link
			SET redeemed_at = now(), recipient_user_id = ?, recipient_fp = pass.fp(?), pass_expires_at = now() + make_interval(days => pass_days)
			WHERE link_id = ? RETURNING pass_expires_at`, req.UserID, req.Email, row.LinkID); err != nil {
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
