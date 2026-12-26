package services

import (
	"testing"

	"github.com/go-pg/pg/v10"
)

// Migration 14 creates tier_trial empty and without tier (no migration creates
// that one), a new row is switched off, and the table refuses a zero limit, a
// kind of zero and a second row of a kind.
func TestTierTrialMigration(t *testing.T) {
	db := testDB(t)
	if _, err := db.Exec(`DROP TABLE IF EXISTS public.tier, public.tier_trial CASCADE`); err != nil {
		t.Fatal(err)
	}
	applySQL(t, db, "14_tier_trial.tx.up.sql")

	var n int
	if _, err := db.QueryOne(pg.Scan(&n), `SELECT count(*) FROM public.tier_trial`); err != nil || n != 0 {
		t.Fatalf("rows after up: n=%d err=%v, want 0", n, err)
	}

	var enabled bool
	if _, err := db.QueryOne(pg.Scan(&enabled), `INSERT INTO public.tier_trial (tier_id, kind, resources, days)
		VALUES (0, 1, 1, 1) RETURNING enabled`); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("a row inserted without enabled is on, want off")
	}

	for _, c := range []struct{ constraint, values string }{
		{"tier_trial_resources_check", `(0, 2, 0, 1, 1, 1)`},
		{"tier_trial_days_check", `(0, 2, 1, 0, 1, 1)`},
		{"tier_trial_max_gb_check", `(0, 2, 1, 1, 0, 1)`},
		{"tier_trial_rate_check", `(0, 2, 1, 1, 1, 0)`},
		{"tier_trial_kind_check", `(0, 0, 1, 1, 1, 1)`},
		{"tier_trial_pk", `(0, 1, 1, 1, 1, 1)`},
	} {
		_, err := db.Exec(`INSERT INTO public.tier_trial (tier_id, kind, resources, days, max_gb, rate) VALUES ` + c.values)
		pgErr, ok := err.(pg.Error)
		if !ok || pgErr.Field('n') != c.constraint {
			t.Errorf("insert %s: err=%v, want a refusal by %s", c.values, err, c.constraint)
		}
	}

	applySQL(t, db, "14_tier_trial.tx.down.sql")
	var left bool
	if _, err := db.QueryOne(pg.Scan(&left), `SELECT to_regclass('public.tier_trial') IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	if left {
		t.Fatal("down left the table")
	}
}
