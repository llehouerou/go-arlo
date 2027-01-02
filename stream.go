package arlo

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// stream is what one connection to the event stream knows: its base
// stations, whether each answers pings, the account's Location, each
// camera's latest pictures and the requests awaiting a base's answer. It
// turns what the connection receives into events and does no I/O. Only
// Run's goroutine holds it.
type stream struct {
	bases   []device
	topics  []string // to subscribe to, sorted
	devices Devices
	baseUp  map[string]bool
	loc     location
	images  map[string]LastImages // per camera
	answers map[string]chan error // per transId
}

// newStream reads the account's device list and picks its Location among
// its own and shared ones: the one holding its base stations. An account can
// also see locations of its own with no device, and shared locations name
// their gateways "<ownerId>_<deviceId>".
//
// ponytail: one location with bases only (ours); SetMode would need a
// location argument for accounts with several.
func newStream(userID string, devs []device, own, shared []location) (*stream, error) {
	s := &stream{
		topics: []string{
			"u/" + userID + "/in/userSession/connect",
			"u/" + userID + "/in/userSession/disconnect",
			"u/" + userID + "/in/library/add",
			"u/" + userID + "/in/library/update",
		},
		baseUp:  map[string]bool{},
		images:  map[string]LastImages{},
		answers: map[string]chan error{},
	}
	for _, d := range devs {
		s.topics = append(s.topics, d.Topics...)
		// The device list also holds pseudo devices, like a base's siren
		// under the base's own id.
		if d.Type != "basestation" && d.Type != "camera" {
			continue
		}
		if d.Type == "basestation" {
			s.bases = append(s.bases, d)
		} else {
			s.images[d.ID] = LastImages{Image: d.LastImageURL, Snapshot: d.SnapshotURL}
		}
		dev := Device{ID: d.ID, Name: d.Name, Model: d.Model, Type: d.Type}
		if d.ParentID != d.ID {
			dev.BaseID = d.ParentID
		}
		s.devices = append(s.devices, dev)
	}
	// Each device of a base lists the same topics.
	slices.Sort(s.topics)
	s.topics = slices.Compact(s.topics)

	var found []location
	for _, l := range append(own, shared...) {
		if slices.ContainsFunc(l.Gateways, func(g string) bool {
			return slices.ContainsFunc(s.bases, func(b device) bool { return g == b.ID || strings.HasSuffix(g, "_"+b.ID) })
		}) {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("locations: %d hold a base station, only one is supported", len(found))
	}
	s.loc = found[0]
	return s, nil
}

// pinged takes a base station's answer to a ping and reports its presence
// when it changes. A 401 means the token is void: the error ends the
// connection.
func (s *stream) pinged(b device, err error) ([]Event, error) {
	var refused *apiError
	if errors.As(err, &refused) && refused.status == 401 {
		return nil, fmt.Errorf("arlo: ping %s: %w", b.Name, err)
	}
	up := err == nil
	if was, seen := s.baseUp[b.ID]; seen && was == up {
		return nil, nil
	}
	s.baseUp[b.ID] = up
	return []Event{DeviceState{ID: b.ID, Connected: &up}}, nil
}

// expect returns where the base's answer to the request transID will come:
// nil if the base accepted it.
func (s *stream) expect(transID string) <-chan error {
	ch := make(chan error, 1)
	s.answers[transID] = ch
	return ch
}

// end fails the requests still awaiting an answer, as the connection ends.
func (s *stream) end() {
	for id, ch := range s.answers {
		ch <- errNoAnswer
		delete(s.answers, id)
	}
}

// received turns an event stream message into events, and answers the
// request it answers. errLoggedOut ends the connection; other errors mean an
// unreadable message.
func (s *stream) received(payload []byte) ([]Event, error) {
	var msg packet
	if err := json.Unmarshal(payload, &msg); err != nil {
		return nil, err
	}
	if msg.Action == "logout" {
		return nil, errLoggedOut
	}
	if ch, ok := s.answers[msg.TransID]; ok {
		delete(s.answers, msg.TransID)
		if msg.Action != "is" || msg.Error != nil {
			ch <- fmt.Errorf("base station refused: %s", snippet(payload))
		} else {
			ch <- nil
		}
	}
	// A recording's notices update the camera's image: the first (no event)
	// with its last image, the second with the recording's own thumbnail,
	// seen fresh on receipt. Whether a recording rewrites the last image
	// object is not known.
	if msg.Resource == "mediaUploadNotification" {
		if u := cmp.Or(msg.ThumbnailURL, msg.LastImageURL); u != "" {
			if li, known := s.images[msg.DeviceID]; known {
				li.Image = u
				s.images[msg.DeviceID] = li
			}
		}
	}
	var out []Event
	for _, e := range msg.events() {
		if dm, ok := e.(deviceMode); ok {
			if !slices.ContainsFunc(s.bases, func(b device) bool { return b.ID == dm.ID }) {
				continue
			}
			e = s.modeChanged(dm.Mode)
		}
		if sr, ok := e.(SnapshotReady); ok {
			if li, known := s.images[sr.ID]; known {
				li.Snapshot = sr.URL
				s.images[sr.ID] = li
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// modeChanged reports the Location's mode, read or set.
func (s *stream) modeChanged(m Mode) ModeChanged {
	return ModeChanged{LocationID: s.loc.ID, LocationName: s.loc.Name, Mode: m}
}

// Device is a base station or a camera of the account.
type Device struct {
	ID     string // serial number
	Name   string
	Model  string
	Type   string // "basestation" or "camera"
	BaseID string // parent base station; empty for a base station
}

// Devices lists the account's devices. Run reports it on every connection.
type Devices []Device

// DeviceState is what Arlo reports about a device; nil fields were not part
// of the report.
type DeviceState struct {
	ID        string
	Connected *bool
	Battery   *int  // percent
	On        *bool // a camera's; false while turned off
}

// Motion reports whether a camera sees motion: on connection, then as it
// starts or stops.
type Motion struct {
	ID     string
	Active bool
}

// deviceMode is a device's report of the mode it applies. The stream turns a
// base station's into ModeChanged for its location; it never reaches handlers.
type deviceMode struct {
	ID   string
	Mode Mode
}

func (deviceMode) isEvent()  {}
func (Devices) isEvent()     {}
func (DeviceState) isEvent() {}
func (Motion) isEvent()      {}

// flexBool reads Arlo's booleans, sent either as JSON booleans or as the
// strings "True" and "False".
type flexBool bool

func (b *flexBool) UnmarshalJSON(d []byte) error {
	*b = flexBool(strings.EqualFold(strings.Trim(string(d), `"`), "true"))
	return nil
}

type properties struct {
	ConnectionState *string   `json:"connectionState"`
	BatteryLevel    *int      `json:"batteryLevel"`
	MotionDetected  *flexBool `json:"motionDetected"`
	SnapshotURL     *string   `json:"presignedFullFrameSnapshotUrl"`
	PrivacyActive   *flexBool `json:"privacyActive"`
	SirenState      *string   `json:"sirenState"` // a base station's: on or off
}

// events are what a device's properties report: its state, and whether it
// sees motion. A base station's answer to "get devices" carries the same
// properties as a camera's own packets, so motion is known from connection.
func (p properties) events(id string) []Event {
	var out []Event
	s := DeviceState{ID: id, Battery: p.BatteryLevel}
	if p.ConnectionState != nil {
		up := *p.ConnectionState == "available"
		s.Connected = &up
	}
	if p.PrivacyActive != nil {
		on := !bool(*p.PrivacyActive)
		s.On = &on
	}
	if s.Connected != nil || s.Battery != nil || s.On != nil {
		out = append(out, s)
	}
	if p.MotionDetected != nil {
		out = append(out, Motion{ID: id, Active: bool(*p.MotionDetected)})
	}
	if p.SnapshotURL != nil {
		out = append(out, SnapshotReady{ID: id, URL: *p.SnapshotURL})
	}
	if p.SirenState != nil {
		out = append(out, Siren{ID: id, On: *p.SirenState == "on"})
	}
	return out
}

// packet is the part of an event stream message we read. properties and
// devices vary in shape between packets, so they are decoded on demand.
type packet struct {
	Action     string          `json:"action"`
	Resource   string          `json:"resource"`
	TransID    string          `json:"transId"` // a request's, echoed by its answer
	Error      json.RawMessage `json:"error"`
	States     json.RawMessage `json:"states"`
	Properties json.RawMessage `json:"properties"`
	Devices    json.RawMessage `json:"devices"`
	// A mediaUploadNotification's.
	DeviceID     string `json:"deviceId"`
	ContentURL   string `json:"presignedContentUrl"`
	ThumbnailURL string `json:"presignedThumbnailUrl"`
	LastImageURL string `json:"presignedLastImageUrl"`
}

// events turns a packet into events. See pyaarlo's docs/packets.md: a base
// station answers "get devices" with its children's full state (resource
// "devices"), cameras push changes as they happen (resource
// "cameras/<id>") and a mode change shows as every device's
// "devices/<id>/states" with its activeMode. A base reports its siren as
// "siren/<id>", on, then off once its duration ends. A new recording comes as a
// "mediaUploadNotification" with its content URL. Packets of an unexpected
// shape yield nothing.
func (m packet) events() []Event {
	var out []Event
	switch {
	case m.Resource == "devices":
		var devs map[string]struct {
			Properties properties `json:"properties"`
		}
		if json.Unmarshal(m.Devices, &devs) != nil {
			return nil
		}
		for _, id := range slices.Sorted(maps.Keys(devs)) {
			out = append(out, devs[id].Properties.events(id)...)
		}
	case strings.HasPrefix(m.Resource, "cameras/"):
		var p properties
		if json.Unmarshal(m.Properties, &p) != nil {
			return nil
		}
		id, _, _ := strings.Cut(strings.TrimPrefix(m.Resource, "cameras/"), "/")
		out = p.events(id)
	case strings.HasPrefix(m.Resource, "devices/") && strings.HasSuffix(m.Resource, "/states"):
		var s struct {
			ActiveMode Mode `json:"activeMode"`
		}
		if json.Unmarshal(m.States, &s) != nil || s.ActiveMode == "" {
			return nil
		}
		id := strings.TrimSuffix(strings.TrimPrefix(m.Resource, "devices/"), "/states")
		out = append(out, deviceMode{ID: id, Mode: s.ActiveMode})
	case strings.HasPrefix(m.Resource, "siren/"):
		var p properties
		if json.Unmarshal(m.Properties, &p) != nil || p.SirenState == nil {
			return nil
		}
		out = append(out, Siren{ID: strings.TrimPrefix(m.Resource, "siren/"), On: *p.SirenState == "on"})
	case m.Resource == "mediaUploadNotification" && m.ContentURL != "":
		out = append(out, recordingAdded(m.DeviceID, m.ContentURL, m.ThumbnailURL))
	}
	return out
}
