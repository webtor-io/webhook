-- E-mail lookups in the Patreon history: Friends Pass check 8 of /pass/redeem
-- (services/pass_redeem.go, patreonHistoryByEmail) and the declined-card lookup by
-- e-mail. Readers write the expression character for character as below.
-- Not .tx: CONCURRENTLY cannot run in a transaction, and it does not hold webhook
-- inserts while it builds. Migrations run at startup, before the probes answer, so on
-- a large table build the index by hand first; IF NOT EXISTS then makes this a no-op.
-- An INVALID index left by a broken build is skipped too: DROP INDEX CONCURRENTLY
-- patreon.message_member_email_lower_idx, then build it again.
CREATE INDEX CONCURRENTLY IF NOT EXISTS message_member_email_lower_idx
    ON patreon.message (lower(payload->'data'->'attributes'->>'email'));
