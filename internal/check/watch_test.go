package check

import (
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

var watchFrom = time.Date(2026, 12, 28, 22, 0, 0, 0, time.Local)

// overnight returns a Watch, and a function that updates it every second up to that moment.
func overnight() (*Watch, func(until time.Duration, s dante.Snapshot)) {
	w, at := NewWatch(watchFrom), time.Duration(0)
	return w, func(until time.Duration, s dante.Snapshot) {
		for at < until {
			at += time.Second
			w.Add(watchFrom.Add(at), s)
		}
	}
}

func sending(late uint32) dante.Snapshot {
	return dante.Snapshot{Up: true, Heard: watchFrom, Flows: []dante.Flow{{Key: "mixer 1", Number: 2, Sender: "PC", Receiver: "Mixer",
		Latency: 2 * time.Millisecond, Peak: 2 * time.Millisecond, PeakAt: watchFrom, Limit: 6 * time.Millisecond, Counted: true, NewLate: late}}}
}

// expect compares the events, and the start and level of the result.
func expect(t *testing.T, w *Watch, level Level, found string, events ...string) {
	t.Helper()
	var got []string
	for _, e := range w.Events() {
		got = append(got, e.String())
	}
	if got, want := strings.Join(got, "\n"), strings.Join(events, "\n"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if r := w.Result(); r.Level != level || !strings.HasPrefix(r.Found, found) {
		t.Errorf("%+v", r)
	}
}

func TestWatchShowsPattern(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	run(time.Hour, sending(0))
	expect(t, w, Good, "Measured for 1 h, 0 events")
	run(time.Hour+time.Second, sending(3))
	run(time.Hour+4*time.Second, sending(3))
	run(time.Hour+5*time.Second, sending(5)) // still the same event
	run(5*time.Hour, sending(5))
	run(5*time.Hour+time.Second, sending(12))
	expect(t, w, Bad, "Measured for 5 h 0 min 1 s, 2 events",
		"28 Dec 23:00:01  PC to Mixer, flow 2: 5 late packets, latency up to 2.0 ms, duration 4 s",
		"29 Dec 03:00:01  PC to Mixer, flow 2: 7 late packets, latency up to 2.0 ms, 4 h after the previous such event started")
	var out strings.Builder
	WriteWatch(&out, w.Events(), sending(12))
	if !strings.Contains(out.String(), "PC to Mixer, flow 2: peak latency 2.0 ms of 6.0 ms at 28 Dec 22:00:00, 12 late packets") {
		t.Error(out.String())
	}
}

func TestWatchOthers(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	s := sending(0)
	s.Others = []dante.Flow{{Key: "speaker 0", Number: 1, Sender: dante.UnknownSender, Receiver: "Speaker", NewLate: 1}}
	run(time.Second, s)
	s.Others[0].Sender = "PC" // now we know that it is ours, but it is still the same packet
	s.Flows, s.Others = append(s.Flows, s.Others...), nil
	run(3*time.Minute, s)
	expect(t, w, Warning, "Measured for 3 min, 1 event", "28 Dec 22:00:01  Other flow, unknown sender to Speaker, flow 1: 1 late packet")
}

func TestWatchGaps(t *testing.T) {
	t.Parallel()
	w := NewWatch(watchFrom)
	stale, fresh := sending(0), sending(0)
	stale.Up = false
	stale.Devices = []dante.Device{{Name: "Mixer", Silent: true, Heard: watchFrom}}
	w.Add(watchFrom.Add(time.Second), dante.Snapshot{ListenFailed: true, Missing: "Adapter gone"})
	w.Add(watchFrom.Add(time.Hour), stale) // the PC just woke up
	for i := range 60 {
		now := watchFrom.Add(time.Hour + time.Duration(i+1)*time.Second)
		fresh.Devices = []dante.Device{{Name: "Mixer", Heard: now}}
		w.Add(now, fresh)
	}
	if r := w.Result(); r.Level != Unknown {
		t.Errorf("a good minute hides the gap: %+v", r)
	}
	w.Add(watchFrom.Add(3*time.Hour), stale) // and it slept again
	expect(t, w, Unknown, "Measured for 1 min of 3 h, 3 events",
		"28 Dec 22:00:00  Adapter gone, duration 1 s",
		"28 Dec 22:00:01  No measurements: this PC was asleep or too busy, or its clock changed, duration 59 min 59 s",
		"28 Dec 23:01:00  No measurements: this PC was asleep or too busy, or its clock changed, duration 1 h 59 min, 1 h 0 min 59 s after the previous such event started")
}

func TestWatchSilence(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	s, gone := sending(0), sending(0)
	gone.ListenFailed, gone.Missing = true, "Adapter gone"
	s.Devices = []dante.Device{{Name: "Mixer", Silent: true, Heard: watchFrom.Add(50 * time.Second)}}
	gone.Devices = s.Devices
	run(time.Minute, sending(0))
	run(2*time.Minute, s)
	run(3*time.Minute, sending(0))
	run(5*time.Minute, gone) // who is silent now is not known
	run(6*time.Minute, s)    // the mixer did not come back: that counts from here
	expect(t, w, Warning, "Measured for 4 min of 6 min, 3 events",
		"28 Dec 22:00:50  No status messages from Mixer, duration 1 min 10 s",
		"28 Dec 22:03:00  Adapter gone, duration 2 min",
		"28 Dec 22:05:00  No status messages from Mixer, duration 1 min, 4 min 10 s after the previous such event started")
}

func TestWatchSilentPC(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	s := sending(0)
	s.Up, s.Missing = false, "No recent messages"
	run(time.Minute, s)
	run(80*time.Second, sending(0))
	s.Heard = watchFrom.Add(80 * time.Second)
	run(100*time.Second, s)
	expect(t, w, Warning, "Measured for 1 min 40 s, 2 events", "28 Dec 22:00:00  No status messages from Dante on this PC, duration 1 min",
		"28 Dec 22:01:20  No status messages from Dante on this PC, duration 20 s, 1 min 20 s after the previous such event started")
	w, run = overnight()
	run(time.Minute, dante.Snapshot{Missing: "No Dante"})
	expect(t, w, Unknown, "Measured for 1 min, 0 events")
}

func TestWatchIsBounded(t *testing.T) {
	t.Parallel()
	for own, level := range map[int]Level{0: Warning, 2: Bad} {
		w := NewWatch(watchFrom)
		for i := range maxEvents + 10 {
			late := sending(uint32(min(i, own)))
			late.Others = []dante.Flow{{Key: "speaker 0", NewLate: uint32(i)}}
			if own == 0 {
				late.Flows = nil
			}
			w.Add(watchFrom.Add(time.Duration(i)*2*time.Minute), late)
		}
		if r := w.Result(); len(w.Events()) != maxEvents || r.Level != level || !strings.Contains(r.Found, "only the last 500 are kept") {
			t.Errorf("%d events, %+v", len(w.Events()), r) // the late packets of this PC are no longer in the list
		}
	}
}
