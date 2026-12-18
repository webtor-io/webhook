-- Friends Pass: gift links and the functions that decide who pays and who may give.
-- Functions are plpgsql on purpose: patreon.member, manual.member and tier are
-- created by hand outside migrations, and plpgsql bodies are not resolved at
-- creation time (LANGUAGE sql would fail on a fresh DB).
CREATE SCHEMA pass;
CREATE TABLE pass.link (
  link_id           uuid PRIMARY KEY,           -- генерирует web-ui: создание идемпотентно, как PUT /invoice/<id>
  code              text NOT NULL UNIQUE,       -- в URL: 128 бит crypto/rand, base32 без паддинга
  giver_payer_key   text NOT NULL,              -- 'patreon:<user_id>' | 'email:<hex fp>' — по оплате, не по аккаунту
  giver_user_id     text NOT NULL,              -- аккаунт web-ui, создавший ссылку
  giver_tier_id     smallint NOT NULL,          -- 2|3 на момент выдачи
  pass_tier_id      smallint NOT NULL,          -- тариф подарка: PASS_TIER webhook на момент выдачи (id по имени)
  pass_days         smallint NOT NULL CHECK (pass_days > 0), -- срок подарка: PASS_DAYS webhook на момент выдачи
  created_at        timestamptz NOT NULL DEFAULT now(),
  expires_at        timestamptz NOT NULL,       -- created_at + 30 дней
  redeemed_at       timestamptz,
  recipient_user_id text,
  recipient_fp      bytea,                      -- отпечаток почты получателя; переживает удаление аккаунта
  pass_expires_at   timestamptz,                -- redeemed_at + pass_days
  revoked_at        timestamptz,                -- kill switch / ручной отзыв
  end_announced_at  timestamptz,                -- expire-members опубликовал pass.ended (§6.2)
  CHECK ((redeemed_at IS NULL) = (recipient_fp IS NULL) AND (redeemed_at IS NULL) = (pass_expires_at IS NULL))
);
CREATE UNIQUE INDEX link_recipient_fp_uq ON pass.link (recipient_fp) WHERE recipient_fp IS NOT NULL;  -- один подарок на человека навсегда
CREATE INDEX link_payer_created_idx ON pass.link (giver_payer_key, created_at DESC);

-- The only place the email fingerprint is defined; claims-provider calls it too.
CREATE FUNCTION pass.fp(text) RETURNS bytea LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
    RETURN sha256(convert_to(lower(btrim($1)), 'UTF8'));
END $$;

-- The payer behind an email / Patreon id: 0 or 1 row, highest tier first.
CREATE FUNCTION pass.paid_tier(_email text, _patreon_user_id text)
RETURNS TABLE (tier_id smallint, payer_key text) LANGUAGE plpgsql STABLE AS $$
#variable_conflict use_column
BEGIN
    RETURN QUERY
    SELECT s.tier_id, s.payer_key FROM (
        SELECT m.tier_id::smallint,
               CASE WHEN m.user_id IS NULL THEN 'email:' || encode(pass.fp(m.email), 'hex')
                    ELSE 'patreon:' || m.user_id END AS payer_key
        FROM patreon."member" m
        WHERE NOT m.trial AND m.total > 0
          AND (lower(m.email) = lower(btrim(_email)) OR m.user_id = _patreon_user_id)
        UNION ALL
        SELECT b.tier_id::smallint, 'email:' || encode(pass.fp(b.email), 'hex')
        FROM billing.member b
        WHERE b.expire_at > now() AND lower(b.email) = lower(btrim(_email))
          AND EXISTS (SELECT 1 FROM billing.payment p
                      WHERE p.status = 'finished' AND lower(p.email) = lower(b.email) AND p.tier_id = b.tier_id)
    ) s
    ORDER BY s.tier_id DESC, s.payer_key LIMIT 1;
END $$;

-- Current tier of a payer key; 0 = does not pay.
CREATE FUNCTION pass.payer_paid_tier(_payer_key text) RETURNS smallint LANGUAGE plpgsql STABLE AS $$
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
CREATE FUNCTION pass.giver_tier(_email text, _patreon_user_id text)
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

DO $$
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'webhook')
       AND pg_has_role(current_user, 'webhook', 'member') THEN
        EXECUTE 'ALTER SCHEMA pass OWNER TO webhook';
        EXECUTE 'ALTER TABLE pass.link OWNER TO webhook';
        EXECUTE 'ALTER FUNCTION pass.fp(text) OWNER TO webhook';
        EXECUTE 'ALTER FUNCTION pass.paid_tier(text, text) OWNER TO webhook';
        EXECUTE 'ALTER FUNCTION pass.payer_paid_tier(text) OWNER TO webhook';
        EXECUTE 'ALTER FUNCTION pass.giver_tier(text, text) OWNER TO webhook';
    END IF;
    -- Every column of pass.link but code: the code of a live link is the gift
    -- itself, and no reader under this role needs it. REVOKE first, so that a
    -- table-wide grant from default privileges does not cover code.
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'openclaw_ro') THEN
        EXECUTE 'GRANT USAGE ON SCHEMA pass TO openclaw_ro';
        EXECUTE 'REVOKE ALL ON pass.link FROM openclaw_ro';
        EXECUTE 'GRANT SELECT (link_id, giver_payer_key, giver_user_id, giver_tier_id, pass_tier_id, pass_days,
            created_at, expires_at, redeemed_at, recipient_user_id, recipient_fp, pass_expires_at, revoked_at,
            end_announced_at) ON pass.link TO openclaw_ro';
    END IF;
END $$;
