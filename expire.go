package main

import (
	"context"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	s "github.com/webtor-io/webhook/services"
)

func makeExpireMembersCMD() cli.Command {
	cmd := cli.Command{
		Name:   "expire-members",
		Usage:  "Announces ended Friends Pass gifts and crypto periods as user.updated over JetStream",
		Action: runExpireMembers,
	}
	cmd.Flags = cs.RegisterNATSFlags(cs.RegisterPGFlags([]cli.Flag{}))
	return cmd
}

func runExpireMembers(c *cli.Context) error {
	pg := cs.NewPG(c)
	defer pg.Close()

	n := cs.NewNATS(c)
	if n != nil {
		defer n.Close()
	}

	db := pg.Get()
	if db == nil {
		err := errors.New("postgres is not configured (PG_HOST)")
		log.WithError(err).Error("expire-members failed")
		return err
	}
	passes, crypto, err := s.ExpireMembers(context.Background(), db, n)
	if err != nil {
		log.WithError(err).WithFields(log.Fields{"passes": passes, "crypto": crypto}).Error("expire-members failed")
		return err
	}
	log.WithFields(log.Fields{"passes": passes, "crypto": crypto}).Info("expire-members done")
	return nil
}
