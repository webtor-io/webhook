-- Back to migration 9's bodies. After this, links with 'manual:' keys fail check 4 (giver_not_paying) until up again.

-- Current tier of a payer key; 0 = does not pay.
CREATE OR REPLACE FUNCTION pass.payer_paid_tier(_payer_key text) RETURNS smallint LANGUAGE plpgsql STABLE AS $$
DECLARE
    _t smallint;
    _fp bytea;
BEGIN
    IF _payer_key LIKE 'patreon:%' THEN
        SELECT p.tier_id INTO _t FROM pass.paid_tier(NULL, substr(_payer_key, 9)) p;
    ELSIF _payer_key LIKE 'email:%' OR _payer_key LIKE 'tech:%' THEN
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
        ELSE
            SELECT max(m.tier_id) INTO _t FROM manual.member m
            WHERE (m.expire_at IS NULL OR m.expire_at > now())
              AND lower(btrim(m.email)) LIKE '%.invalid' AND pass.fp(m.email) = _fp;
        END IF;
    END IF;
    RETURN COALESCE(_t, 0);
END $$;

-- Who may give: a payer, or a technical (.invalid) manual account with no limit.
CREATE OR REPLACE FUNCTION pass.giver_tier(_email text, _patreon_user_id text)
RETURNS TABLE (tier_id smallint, payer_key text, unlimited boolean) LANGUAGE plpgsql STABLE AS $$
#variable_conflict use_column
BEGIN
    RETURN QUERY
    SELECT s.tier_id, s.payer_key, s.unlimited FROM (
        SELECT p.tier_id, p.payer_key, false AS unlimited FROM pass.paid_tier(_email, _patreon_user_id) p
        UNION ALL
        SELECT m.tier_id::smallint, 'tech:' || encode(pass.fp(m.email), 'hex'), true
        FROM manual.member m
        WHERE m.tier_id > 0 AND (m.expire_at IS NULL OR m.expire_at > now())
          AND lower(btrim(m.email)) = lower(btrim(_email)) AND lower(btrim(m.email)) LIKE '%.invalid'
    ) s
    ORDER BY s.tier_id DESC, s.payer_key LIMIT 1;
END $$;
