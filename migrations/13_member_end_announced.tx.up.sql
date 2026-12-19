-- expire-members announces the end of each crypto period once (billing.expired
-- on user.updated) and remembers which end it announced. A renewal moves the
-- end to GREATEST(expire_at, now()) + period (services/nowpayments.go), so a
-- new expire_at differs from end_announced_for and its end is announced again.
-- Rows that have already expired are marked here: the first run must not send
-- events for the whole history.
-- Every claims query reads billing.member, and while this ALTER waits for its
-- lock every later reader queues behind it: give up after 3 s instead (as
-- migration 12). The new pod fails to start, the old ones keep serving.
SET LOCAL lock_timeout = '3s';
ALTER TABLE billing.member ADD COLUMN end_announced_for timestamptz;
UPDATE billing.member SET end_announced_for = expire_at WHERE expire_at <= now();
