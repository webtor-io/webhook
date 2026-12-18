package services

import (
	"strings"
	"testing"
)

func TestNewPassConfig(t *testing.T) {
	cases := []struct {
		tier      string
		days, max int
		want      PassConfig
		errHas    string
	}{
		{"", 0, -1, PassConfig{}, ""},
		{" ", 0, -1, PassConfig{}, ""},
		{" Silver ", 14, 0, PassConfig{"silver", 14, 0}, ""},
		{"silver", 0, 0, PassConfig{}, "PASS_DAYS"},
		{"silver", 366, 0, PassConfig{}, "PASS_DAYS"},
		{"silver", 1, 0, PassConfig{"silver", 1, 0}, ""},
		{"silver", 365, 3000, PassConfig{"silver", 365, 3000}, ""},
		{"silver", 14, -1, PassConfig{}, "PASS_MAX_ACTIVE"},
	}
	for _, c := range cases {
		got, err := newPassConfig(c.tier, c.days, c.max)
		if c.errHas == "" {
			if err != nil || got != c.want {
				t.Errorf("%+v: got %+v, %v", c, got, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.errHas) {
			t.Errorf("%+v: want error with %q, got %v", c, c.errHas, err)
		}
	}
	if (PassConfig{}).Enabled() || !(PassConfig{Tier: "silver"}).Enabled() {
		t.Error("Enabled must follow Tier")
	}
}
