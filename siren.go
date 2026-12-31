package arlo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Siren reports whether a base station's siren sounds, as the base announces
// it: in its answer to SirenOn or SirenOff, or when it changes otherwise.
type Siren struct {
	ID string // the base station's
	On bool
}

func (Siren) isEvent() {}

// SirenMaxDuration is the longest SirenOn accepts: pyaarlo's default. What
// the base itself accepts is not known.
const SirenMaxDuration = 5 * time.Minute

// SirenOn sounds a base station's siren for d, in whole seconds from one
// second to SirenMaxDuration, at volume 1 to 8. The base stops it alone
// after d: the stop goes through Arlo's cloud, so d is the only stop when
// the network is down. It returns once the base has accepted, as it answers
// on the Event stream; ctx bounds the wait. It waits for Run's connection.
func (c *Client) SirenOn(ctx context.Context, baseID string, d time.Duration, volume int) error {
	if d < time.Second || d > SirenMaxDuration {
		return fmt.Errorf("arlo: siren on: duration %v not in 1s-%v", d, SirenMaxDuration)
	}
	if volume < 1 || volume > 8 {
		return fmt.Errorf("arlo: siren on: volume %d not in 1-8", volume)
	}
	return c.setBase(ctx, "siren on", baseID, "siren", map[string]any{
		"sirenState": "on", "duration": int(d / time.Second), "volume": volume, "pattern": "alarm",
	})
}

// SirenOff silences a base station's siren, as SirenOn.
func (c *Client) SirenOff(ctx context.Context, baseID string) error {
	return c.setBase(ctx, "siren off", baseID, "siren", map[string]any{"sirenState": "off"})
}

// errNoAnswer is a request's error when its connection ends first.
var errNoAnswer = errors.New("connection ended before the base station answered")

// setBase sets a resource of a base station and waits for the base's answer:
// Arlo's own answer only says it relayed the message.
func (c *Client) setBase(ctx context.Context, name, baseID, resource string, props map[string]any) error {
	var answer <-chan error
	err := c.h.do(ctx, name, func(ctx context.Context, st *stream, _ func(Event)) error {
		i := slices.IndexFunc(st.bases, func(b device) bool { return b.ID == baseID })
		if i < 0 {
			return fmt.Errorf("no base station %s", baseID)
		}
		body := map[string]any{"action": "set", "resource": resource, "publishResponse": true, "properties": props}
		if err := c.api.notify(ctx, st.bases[i], body); err != nil {
			return err
		}
		// Run's goroutine reads the answer only after this returns.
		answer = st.expect(body["transId"].(string))
		return nil
	})
	if err != nil {
		return err
	}
	select {
	case err := <-answer:
		if err != nil {
			return fmt.Errorf("arlo: %s: %w", name, err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
