package services

import (
	"context"
	"time"

	"github.com/go-pg/pg/v10"
	"github.com/pkg/errors"
	cs "github.com/webtor-io/common-services"
)

// expireMembers announces every ended Friends Pass gift (term over or revoked)
// and every ended crypto period, one user.updated each, and marks a row only
// after publish confirmed its event. Both conditions wait 2 minutes past the
// end: the claims caches (claims-provider and web-ui, 60 s each) must have
// dropped the old tier, or another web-ui pod would raise the Vault balance
// back from its cache. The first failed publish or mark stops the run: without
// NATS every next publish would wait for its own timeout.
func expireMembers(ctx context.Context, db *pg.DB, publish func(UserUpdated) error) (passes, crypto int, err error) {
	var links []struct {
		LinkID          string
		RecipientUserID string
	}
	if _, err = db.QueryContext(ctx, &links, `
		SELECT link_id::text, recipient_user_id FROM pass.link
		WHERE redeemed_at IS NOT NULL AND end_announced_at IS NULL
		  AND (pass_expires_at <= now() - interval '2 minutes' OR revoked_at <= now() - interval '2 minutes')`); err != nil {
		return 0, 0, errors.Wrap(err, "failed to select ended passes")
	}
	for _, l := range links {
		if err = publish(UserUpdated{UserID: l.RecipientUserID, Source: "pass", Event: "pass.ended"}); err != nil {
			return passes, crypto, errors.Wrapf(err, "failed to announce the end of link %s", l.LinkID)
		}
		if _, err = db.ExecContext(ctx, `UPDATE pass.link SET end_announced_at = now() WHERE link_id = ? AND end_announced_at IS NULL`, l.LinkID); err != nil {
			return passes, crypto, errors.Wrapf(err, "failed to mark link %s announced", l.LinkID)
		}
		passes++
	}

	var members []struct {
		Email    string
		TierID   int
		ExpireAt time.Time
	}
	if _, err = db.QueryContext(ctx, &members, `
		SELECT email, tier_id, expire_at FROM billing.member
		WHERE expire_at <= now() - interval '2 minutes' AND end_announced_for IS DISTINCT FROM expire_at`); err != nil {
		return passes, crypto, errors.Wrap(err, "failed to select ended crypto periods")
	}
	for _, m := range members {
		if err = publish(UserUpdated{Email: m.Email, Source: "crypto", Event: "billing.expired"}); err != nil {
			return passes, crypto, errors.Wrapf(err, "failed to announce the end of a crypto period (tier %d)", m.TierID)
		}
		// expire_at as read: a renewal that landed after the read keeps its own end unannounced.
		if _, err = db.ExecContext(ctx, `UPDATE billing.member SET end_announced_for = expire_at
			WHERE email = ? AND tier_id = ? AND expire_at = ?`, m.Email, m.TierID, m.ExpireAt); err != nil {
			return passes, crypto, errors.Wrapf(err, "failed to mark a crypto period announced (tier %d)", m.TierID)
		}
		crypto++
	}
	return passes, crypto, nil
}

// ExpireMembers runs expireMembers over JetStream. It needs NATS before it
// reads anything: without a confirmed publish no end may be marked.
func ExpireMembers(ctx context.Context, db *pg.DB, n *cs.NATS) (passes, crypto int, err error) {
	if n == nil {
		return 0, 0, errors.New("NATS is not configured (NATS_SERVICE_HOST): expire-members marks an end only after JetStream confirms its event")
	}
	nc := n.Get()
	if nc == nil {
		return 0, 0, errors.New("failed to connect to NATS")
	}
	js, err := nc.JetStream()
	if err != nil {
		return 0, 0, errors.Wrap(err, "failed to get JetStream")
	}
	return expireMembers(ctx, db, func(m UserUpdated) error { return publishUserUpdatedJS(js, m) })
}
