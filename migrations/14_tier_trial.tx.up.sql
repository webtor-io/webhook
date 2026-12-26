-- What an account of a tier may try free, a row per kind. kind is a number of
-- claims-provider's TrialKind (proto/claims-provider.proto): 1 vault, 2 film,
-- 3 stremio; a number is never reused. resources tries of
-- days days each; max_gb is the largest torrent, NULL = none set (a kind that
-- needs one, vault, is then not offered); rate in Mbit/s, NULL = the speed is
-- not changed (not "unlimited", as in tier). enabled = false stops new tries
-- only. Filled by hand, as price is, hence no seed and no key to tier.
CREATE TABLE public.tier_trial (
	tier_id   smallint NOT NULL,
	kind      smallint NOT NULL CHECK (kind > 0),
	enabled   boolean  NOT NULL DEFAULT false,
	resources smallint NOT NULL CHECK (resources > 0),
	days      smallint NOT NULL CHECK (days > 0),
	max_gb    integer  NULL CHECK (max_gb > 0),
	rate      bigint   NULL CHECK (rate > 0),
	CONSTRAINT tier_trial_pk PRIMARY KEY (tier_id, kind)
);
-- For whoever edits the rows by hand: \d+ shows it.
COMMENT ON COLUMN public.tier_trial.kind IS '1 vault, 2 film, 3 stremio (claims-provider, enum TrialKind)';
