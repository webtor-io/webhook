package services

import (
	"strings"

	"github.com/pkg/errors"
	"github.com/urfave/cli"
)

const (
	passTierFlag      = "pass-tier"
	passDaysFlag      = "pass-days"
	passMaxActiveFlag = "pass-max-active"
)

// PassConfig holds Friends Pass settings. Passes are on only when Tier is set.
type PassConfig struct {
	Tier      string // PASS_TIER: lower + TrimSpace; "" = Friends Pass is not configured
	Days      int    // PASS_DAYS: 1…365
	MaxActive int    // PASS_MAX_ACTIVE: 0 = no ceiling
}

func (c PassConfig) Enabled() bool { return c.Tier != "" }

func RegisterPassFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{Name: passTierFlag, Usage: "Friends Pass tier; empty disables passes", EnvVar: "PASS_TIER", Value: ""},
		cli.IntFlag{Name: passDaysFlag, Usage: "Friends Pass term in days (1-365)", EnvVar: "PASS_DAYS", Value: 0},
		cli.IntFlag{Name: passMaxActiveFlag, Usage: "Friends Pass ceiling of active passes, 0 = none", EnvVar: "PASS_MAX_ACTIVE", Value: 0},
	)
}

func NewPassConfig(c *cli.Context) (PassConfig, error) {
	return newPassConfig(c.String(passTierFlag), c.Int(passDaysFlag), c.Int(passMaxActiveFlag))
}

func newPassConfig(tier string, days, maxActive int) (PassConfig, error) {
	tier = strings.ToLower(strings.TrimSpace(tier))
	if tier == "" {
		return PassConfig{}, nil
	}
	if days < 1 || days > 365 {
		return PassConfig{}, errors.Errorf("PASS_DAYS=%d is outside 1…365 while PASS_TIER is set", days)
	}
	if maxActive < 0 {
		return PassConfig{}, errors.Errorf("PASS_MAX_ACTIVE=%d must be 0 (no ceiling) or more", maxActive)
	}
	return PassConfig{Tier: tier, Days: days, MaxActive: maxActive}, nil
}
