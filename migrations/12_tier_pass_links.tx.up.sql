-- Friends Pass links a giver of this tier may create per UTC calendar month;
-- 0 = the tier cannot give. public.tier is managed by hand, so a new tier
-- gets its number by an UPDATE. No migration creates tier: on a database
-- without it (local dev) this is skipped, as in migration 7.
DO $$
BEGIN
    IF to_regclass('public.tier') IS NOT NULL THEN
        ALTER TABLE public.tier
            ADD COLUMN pass_links_per_month smallint NOT NULL DEFAULT 0
            CHECK (pass_links_per_month >= 0);
        UPDATE public.tier SET pass_links_per_month = 3 WHERE name = 'silver';
        UPDATE public.tier SET pass_links_per_month = 5 WHERE name IN ('gold', 'sparkling');
    END IF;
END
$$;
