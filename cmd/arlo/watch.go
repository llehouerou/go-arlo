package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	arlo "github.com/llehouerou/go-arlo"
)

func watch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	config := configFlags(fs)
	_ = fs.Parse(args)
	cfg, err := config()
	if err != nil {
		return err
	}
	return arlo.New(cfg).Run(ctx, func(e arlo.Event) {
		fmt.Println(time.Now().Format(time.TimeOnly), describe(e))
	})
}

func describe(e arlo.Event) string {
	switch e := e.(type) {
	case arlo.Connection:
		return fmt.Sprintf("connection up=%v", e.Up)
	case arlo.Devices:
		s := "devices:"
		for _, d := range e {
			s += fmt.Sprintf("\n  %s %s %q (%s) base=%q", d.Type, d.ID, d.Name, d.Model, d.BaseID)
		}
		return s
	case arlo.DeviceState:
		s := "state " + e.ID
		if e.Connected != nil {
			s += fmt.Sprintf(" connected=%v", *e.Connected)
		}
		if e.Battery != nil {
			s += fmt.Sprintf(" battery=%d%%", *e.Battery)
		}
		if e.On != nil {
			s += fmt.Sprintf(" on=%v", *e.On)
		}
		return s
	case arlo.Motion:
		return fmt.Sprintf("motion %s active=%v", e.ID, e.Active)
	case arlo.ModeChanged:
		return fmt.Sprintf("mode %s (%s) %s", e.LocationName, e.LocationID, e.Mode)
	case arlo.SnapshotReady:
		return fmt.Sprintf("snapshot %s %s", e.ID, e.URL)
	case arlo.Siren:
		return fmt.Sprintf("siren %s on=%v", e.ID, e.On)
	case arlo.RecordingAdded:
		return fmt.Sprintf("recording %s created %s %s", e.CameraID, e.Created.Local().Format(time.DateTime), e.ContentType)
	}
	return fmt.Sprintf("%#v", e)
}
