-- DROP COLUMN waits for the same lock on tier as the up: give up after 3 s (see the up).
SET LOCAL lock_timeout = '3s';
ALTER TABLE IF EXISTS public.tier DROP COLUMN IF EXISTS pass_links_per_month;
