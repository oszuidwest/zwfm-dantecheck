package dante

import (
	"maps"
	"slices"
	"testing"
	"time"
)

const heartbeatHeader = "fffe 0000 0007 0000 0200 00ff fe00 0001 4175 6469 6e61 7465 0000 0000 0000 0000"

func TestParseHeartbeat(t *testing.T) {
	t.Parallel()
	const (
		latency = "0020 8003 0004 0014 0001 0000 0002 0000 0018 0000 0000 bb80" + "0000 01e0 0000 0000"
		late    = "0018 8004 0004 000c 0001 0000 0001 0001 0014 0000" + "0000 0009"
		unknown = "0008 8777 0102 0304"
	)
	good := message(t, heartbeatHeader, latency, unknown, late)
	h, err := parseHeartbeat(good)
	if err != nil || h.id != "020000fffe000001" || h.sequence != 7 || h.slots != 2 ||
		!maps.Equal(h.latency, map[int]time.Duration{0: 10 * time.Millisecond}) || !maps.Equal(h.late, map[int]uint32{1: 9}) {
		t.Errorf("%+v, %v", h, err)
	}
	for n := range good {
		if _, err := parseHeartbeat(good[:n]); err == nil {
			t.Errorf("a message cut off at %d bytes was accepted", n)
		}
	}
	for name, change := range map[string]func(b []byte){
		"other protocol":     func(b []byte) { b[1] = 0xFF },
		"record without end": func(b []byte) { b[33] = 0 },
		"odd record":         func(b []byte) { b[33] = 0x1f },
		"record too long":    func(b []byte) { b[32] = 1 },
	} {
		b := slices.Clone(good)
		change(b)
		if _, err := parseHeartbeat(b); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// One bad record does not spoil the others.
	for name, bad := range map[string]string{
		"values out of bounds": "0018 8004 0004 000c 0001 0000 0004 0001 0014 0000 0000 0009",
		"too many slots":       "0018 8004 0004 000c 0001 0000 0001 ffff 0014 0000 0000 0009",
		"no sample rate":       "0020 8003 0004 0014 0001 0000 0002 0000 0018 0000 0000 0000 0000 01e0 0000 0000",
	} {
		h, err := parseHeartbeat(message(t, heartbeatHeader, bad, late))
		if err != nil || len(h.latency) > 0 || !maps.Equal(h.late, map[int]uint32{1: 9}) {
			t.Errorf("%s: %+v, %v", name, h, err)
		}
	}
}

func TestSequence(t *testing.T) {
	t.Parallel()
	type in struct {
		number uint16
		after  time.Duration
	}
	const tick = 400 * time.Millisecond
	for _, c := range []struct {
		name   string
		in     []in
		missed int // before the last message
		fresh  bool
	}{
		{"first", []in{{7, 0}}, 0, true},
		{"next", []in{{7, 0}, {8, tick}}, 0, true},
		{"twice", []in{{7, 0}, {7, 0}}, 0, false},
		{"seen before", []in{{7, 0}, {8, tick}, {7, 0}}, 0, false},
		{"gap", []in{{7, 0}, {11, tick}}, 3, true},
		{"too late", []in{{7, 0}, {9, tick}, {8, 0}}, 0, false},
		{"around zero", []in{{65535, 0}, {0, tick}}, 0, true},
		{"gap around zero", []in{{65534, 0}, {1, tick}}, 2, true},
		{"silent for 36 seconds", []in{{7, 0}, {115, 36 * time.Second}}, 107, true},
		{"restart, lower", []in{{5000, 0}, {1, tick}}, 0, true},
		{"restart, just below", []in{{20, 0}, {1, 36 * time.Second}}, 0, true},
		{"restart, higher", []in{{7, 0}, {20000, 36 * time.Second}}, 0, true},
	} {
		var s sequence
		var missed int
		var fresh bool
		now := time.Unix(1, 0)
		for _, m := range c.in {
			now = now.Add(m.after)
			missed, fresh = s.next(m.number, now)
		}
		if missed != c.missed || fresh != c.fresh {
			t.Errorf("%s: missed %d, fresh %v", c.name, missed, fresh)
		}
	}
}
