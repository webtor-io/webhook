-- DROP COLUMN waits for the same lock on billing.member as the up: give up after 3 s (see the up).
SET LOCAL lock_timeout = '3s';
ALTER TABLE billing.member DROP COLUMN end_announced_for;
