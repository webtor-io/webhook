-- Friends Pass: manual.member holders give too (owner decision 18.12).
-- A non-.invalid manual row of Silver or higher gives with the payers' monthly
-- limit, counted per email under the key 'manual:<hex pass.fp(email)>'; check 4 at
-- redeem needs that row still active. The row is found by the account's email or
-- by the email of its linked Patreon account, as claims find it (public.claim).
-- .invalid rows stay test givers without a limit under 'tech:'. pass.paid_tier
-- ("really pays") is unchanged: manual is not in it. CREATE OR REPLACE keeps the
-- owner and grants set by migration 9.

-- Current tier of a payer key; 0 = does not pay (manual: = the active non-.invalid rows of one email).
CREATE OR REPLACE FUNCTION pass.payer_paid_tier(_payer_key text) RETURNS smallint LANGUAGE plpgsql STABLE AS $$
DECLARE
    _t smallint;
    _fp bytea;
BEGIN
    IF _payer_key LIKE 'patreon:%' THEN
        SELECT p.tier_id INTO _t FROM pass.paid_tier(NULL, substr(_payer_key, 9)) p;
    ELSIF _payer_key LIKE 'email:%' OR _payer_key LIKE 'tech:%' OR _payer_key LIKE 'manual:%' THEN
        BEGIN
            _fp := decode(substr(_payer_key, strpos(_payer_key, ':') + 1), 'hex');
        EXCEPTION WHEN OTHERS THEN
            RETURN 0;
        END;
        IF _payer_key LIKE 'email:%' THEN
            SELECT max(s.tier_id) INTO _t FROM (
                SELECT m.tier_id FROM patreon."member" m
                WHERE NOT m.trial AND m.total > 0 AND pass.fp(m.email) = _fp
                UNION ALL
                SELECT b.tier_id FROM billing.member b
                WHERE b.expire_at > now() AND pass.fp(b.email) = _fp
                  AND EXISTS (SELECT 1 FROM billing.payment p
                              WHERE p.status = 'finished' AND lower(p.email) = lower(b.email) AND p.tier_id = b.tier_id)
            ) s;
        ELSIF _payer_key LIKE 'manual:%' THEN
            SELECT max(m.tier_id) INTO _t FROM manual.member m
            WHERE (m.expire_at IS NULL OR m.expire_at > now())
              AND lower(btrim(m.email)) NOT LIKE '%.invalid' AND pass.fp(m.email) = _fp;
        ELSE
            SELECT max(m.tier_id) INTO _t FROM manual.member m
            WHERE (m.expire_at IS NULL OR m.expire_at > now())
              AND lower(btrim(m.email)) LIKE '%.invalid' AND pass.fp(m.email) = _fp;
        END IF;
    END IF;
    RETURN COALESCE(_t, 0);
END $$;

-- Who may give: a payer, a manual.member holder (limited, 'manual:') or a
-- technical .invalid manual account (unlimited, 'tech:'). Highest tier wins; on a
-- tie of tier a paid source wins (rank), so real payers stay in the payer metrics.
-- A manual row matches the account's email or its linked Patreon email; the key is
-- the row's own email.
CREATE OR REPLACE FUNCTION pass.giver_tier(_email text, _patreon_user_id text)
RETURNS TABLE (tier_id smallint, payer_key text, unlimited boolean) LANGUAGE plpgsql STABLE AS $$
#variable_conflict use_column
BEGIN
    RETURN QUERY
    SELECT s.tier_id, s.payer_key, s.unlimited FROM (
        SELECT p.tier_id, p.payer_key, false AS unlimited, 0 AS rank FROM pass.paid_tier(_email, _patreon_user_id) p
        UNION ALL
        SELECT m.tier_id::smallint,
               CASE WHEN lower(btrim(m.email)) LIKE '%.invalid' THEN 'tech:' ELSE 'manual:' END || encode(pass.fp(m.email), 'hex'),
               lower(btrim(m.email)) LIKE '%.invalid', 1
        FROM manual.member m
        WHERE m.tier_id > 0 AND (m.expire_at IS NULL OR m.expire_at > now())
          AND (lower(btrim(m.email)) = lower(btrim(_email))
               OR lower(btrim(m.email)) IN (SELECT lower(btrim(pm.email)) FROM patreon."member" pm
                                            WHERE pm.user_id = _patreon_user_id))
    ) s
    ORDER BY s.tier_id DESC, s.rank, s.payer_key LIMIT 1;
END $$;
