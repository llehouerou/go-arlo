package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	arlo "github.com/llehouerou/go-arlo"
)

// siren sounds or silences a base station's siren, then prints events for a
// while: what the base reports, as when the siren stops alone.
func siren(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("siren", flag.ExitOnError)
	config := configFlags(fs)
	duration := fs.Duration("duration", 10*time.Second, "how long the siren sounds, at most "+arlo.SirenMaxDuration.String())
	volume := fs.Int("volume", 1, "siren volume, 1 to 8")
	watch := fs.Duration("watch", time.Minute, "how long to print events once the base answered")
	_ = fs.Parse(args)
	id, state := fs.Arg(0), fs.Arg(1)
	if id == "" || (state != "on" && state != "off") {
		return errors.New("siren: want <base station id> on|off")
	}
	cfg, err := config()
	if err != nil {
		return err
	}
	show := func(e arlo.Event) { fmt.Println(time.Now().Format(time.TimeOnly), describe(e)) }
	return withRun(ctx, cfg, show, func(ctx context.Context, c *arlo.Client) error {
		sctx, stop := soon(ctx)
		defer stop()
		if state == "on" {
			err = c.SirenOn(sctx, id, *duration, *volume)
		} else {
			err = c.SirenOff(sctx, id)
		}
		if err != nil {
			return err
		}
		fmt.Println(time.Now().Format(time.TimeOnly), "siren", state, "accepted")
		select {
		case <-time.After(*watch):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}
