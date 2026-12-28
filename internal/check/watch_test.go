package check

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

var watchFrom = time.Date(2026, 12, 28, 22, 0, 0, 0, time.Local)

// overnight returns a Watch, and a function that updates it every second up to that moment.
func overnight() (*Watch, func(until time.Duration, s dante.Snapshot, err error)) {
	w, at := NewWatch(watchFrom), time.Duration(0)
	return w, func(until time.Duration, s dante.Snapshot, err error) {
		for at < until {
			at += time.Second
			w.Add(watchFrom.Add(at), s, err)
		}
	}
}

func sending(late uint32) dante.Snapshot {
	return dante.Snapshot{Up: true, Complete: true, Heard: watchFrom, Flows: []dante.Flow{{Key: "mixer 1", Number: 2, Sender: "PC", Receiver: "Mixer",
		Latency: 2 * time.Millisecond, Peak: 2 * time.Millisecond, PeakAt: watchFrom, Limit: 6 * time.Millisecond, Counted: true, NewLate: late}}}
}

func texts(w *Watch) string {
	var lines []string
	for _, e := range w.Events() {
		lines = append(lines, e.String())
	}
	return strings.Join(lines, "\n")
}

func TestWatchShowsPattern(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	run(time.Hour, sending(0), nil)
	if r := w.Result(); r.Level != Good || r.Found != "Measured for 1 h, 0 events" {
		t.Errorf("quiet hour: %+v", r)
	}
	run(time.Hour+time.Second, sending(3), nil)
	run(time.Hour+4*time.Second, sending(5), nil) // still the same event
	run(5*time.Hour, sending(5), nil)
	run(5*time.Hour+time.Second, sending(12), nil)
	want := "28 Dec 23:00:01  PC to Mixer, flow 2: 5 late packets, latency up to 2.0 ms, over 1 s\n" +
		"29 Dec 03:00:01  PC to Mixer, flow 2: 7 late packets, latency up to 2.0 ms, 4 h after the previous one started"
	if got := texts(w); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if r := w.Result(); r.Level != Bad {
		t.Errorf("late packets: %+v", r)
	}
	var out strings.Builder
	WriteWatch(&out, w.Events(), w.Flows())
	if !strings.Contains(out.String(), "PC to Mixer, flow 2: peak latency 2.0 ms of 6.0 ms at 28 Dec 22:00:00, 12 late packets") {
		t.Error(out.String())
	}
}

func TestWatchGaps(t *testing.T) {
	t.Parallel()
	w := NewWatch(watchFrom)
	stale, fresh := sending(0), sending(0)
	stale.Up = false
	stale.Devices = []dante.Device{{ID: "mixer", Name: "Mixer", Silent: true, Heard: watchFrom}}
	fresh.Devices = []dante.Device{{ID: "mixer", Name: "Mixer"}}
	w.Add(watchFrom.Add(time.Second), fresh, nil)
	w.Add(watchFrom.Add(time.Hour), stale, nil) // the PC just woke up
	for i := range 60 {
		w.Add(watchFrom.Add(time.Hour+time.Duration(i+1)*time.Second), fresh, nil)
	}
	if got := texts(w); got != "28 Dec 22:00:01  No measurements: this PC was asleep or too busy, or its clock changed, for 59 min 59 s" {
		t.Error(got)
	}
	if r := w.Result(); r.Level != Unknown || !strings.HasPrefix(r.Found, "Measured for 1 min 1 s of 1 h 1 min") {
		t.Errorf("a night with a gap is not good: %+v", r)
	}
}

func TestWatchErrorBeforeSleep(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	run(5*time.Second, dante.Snapshot{}, errors.New("adapter gone"))
	w.Add(watchFrom.Add(time.Hour), sending(0), nil)
	if got := texts(w); !strings.Contains(got, "Adapter gone, for 4 s\n") {
		t.Error("sleep counts as a listening error:", got)
	}
}

func TestWatchSilence(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	s := sending(0)
	s.Devices = []dante.Device{{ID: "mixer", Name: "Mixer"}}
	run(time.Minute, s, nil)
	s.Devices[0].Silent, s.Devices[0].Heard = true, watchFrom.Add(50*time.Second)
	run(2*time.Minute, s, nil)
	if got := texts(w); got != "28 Dec 22:00:50  Mixer sent no Dante status messages, still going on" {
		t.Error(got)
	}
	s.Devices[0].Silent = false
	run(3*time.Minute, s, nil)
	run(3*time.Minute+3*time.Second, dante.Snapshot{}, errors.New("the network adapter is gone"))
	run(4*time.Minute, s, nil)
	want := "28 Dec 22:00:50  Mixer sent no Dante status messages, for 1 min 11 s\n28 Dec 22:03:01  The network adapter is gone, for 3 s"
	if got := texts(w); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if r := w.Result(); r.Level != Warning || !strings.HasPrefix(r.Found, "Measured for 3 min 57 s of 4 min, 2 events") {
		t.Errorf("%+v", r)
	}
}

func TestWatchOthers(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	s := sending(0)
	s.Others = []dante.Flow{{Key: "speaker 0", Number: 1, Sender: "Mixer", Receiver: "Speaker", NewLate: 1}}
	run(time.Second, s, nil)
	if got := texts(w); got != "28 Dec 22:00:01  Other flow, Mixer to Speaker, flow 1: 1 late packet" || w.Result().Level != Warning {
		t.Error(got, w.Result())
	}
}

func TestWatchLearnsNames(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	late := sending(3).Flows[0]
	late.Sender = dante.UnknownSender
	run(time.Second, dante.Snapshot{Others: []dante.Flow{late}}, nil)
	run(2*time.Minute, dante.Snapshot{Others: []dante.Flow{late}}, nil)
	late.Sender = "PC"
	run(4*time.Minute, dante.Snapshot{Others: []dante.Flow{late}}, nil)
	run(6*time.Minute, dante.Snapshot{Flows: []dante.Flow{late}}, nil)
	if got := texts(w); got != "28 Dec 22:00:01  PC to Mixer, flow 2: 3 late packets, latency up to 2.0 ms" || w.Result().Level != Bad {
		t.Error(got, w.Result())
	}
	late.Sender = dante.UnknownSender // no answer for a moment
	run(7*time.Minute, dante.Snapshot{Others: []dante.Flow{late}}, nil)
	if got := texts(w); !strings.Contains(got, "  PC to Mixer") {
		t.Error("the name is forgotten:", got)
	}
	late.Sender = "Player" // a new subscription
	run(8*time.Minute, dante.Snapshot{Others: []dante.Flow{late}}, nil)
	if got := texts(w); !strings.Contains(got, "  PC to Mixer") {
		t.Error("the old event got a new name:", got)
	}
}

// If a device does not come back after sleep, there is no proof that it was silent before.
func TestWatchSilenceAfterSleep(t *testing.T) {
	t.Parallel()
	w := NewWatch(watchFrom)
	s := sending(0)
	s.Devices = []dante.Device{{ID: "mixer", Name: "Mixer", Silent: true, Heard: watchFrom}}
	for i := range 20 {
		w.Add(watchFrom.Add(time.Hour+time.Duration(i)*time.Second), s, nil)
	}
	if got := texts(w); !strings.Contains(got, "28 Dec 23:00:00  Mixer sent no Dante status messages") {
		t.Error(got)
	}
	w.Add(watchFrom.Add(3*time.Hour), s, nil) // asleep again, in the middle of the silence
	if got := texts(w); !strings.Contains(got, "Mixer sent no Dante status messages, for 19 s\n") {
		t.Error("sleep counts as silence:", got)
	}
}

func TestWatchSilenceWithoutListening(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	s := sending(0)
	s.Devices = []dante.Device{{ID: "mixer", Name: "Mixer", Silent: true, Heard: watchFrom}}
	run(20*time.Second, s, nil)
	run(time.Hour, dante.Snapshot{}, errors.New("adapter gone"))
	if got := texts(w); !strings.Contains(got, "Mixer sent no Dante status messages, for ") || strings.Contains(got, "messages, for 1 h") {
		t.Error("we cannot hear who is silent without listening:", got)
	}
	if slices.ContainsFunc(w.Flows(), func(f dante.Flow) bool { return f.Counted }) {
		t.Errorf("without listening, no count is recent: %+v", w.Flows())
	}
}

func TestWatchIsBounded(t *testing.T) {
	t.Parallel()
	w := NewWatch(watchFrom)
	for i := range maxEvents + 10 {
		w.Add(watchFrom.Add(time.Duration(i)*2*time.Minute), sending(uint32(i)), nil)
	}
	r := w.Result()
	if n := len(w.Events()); n != maxEvents || r.Level != Bad || !strings.Contains(r.Found, "the last 500 are listed") {
		t.Errorf("%d events, %+v", n, r)
	}
	w = NewWatch(watchFrom)
	for i := range maxEvents + 10 { // only late packets of others
		w.Add(watchFrom.Add(time.Duration(i)*2*time.Minute), dante.Snapshot{Others: sending(uint32(i)).Flows}, nil)
	}
	if r := w.Result(); r.Level != Warning {
		t.Errorf("other flows are not a problem of this PC: %+v", r)
	}
}

// A storm of events does not fill the memory.
func TestWatchForgetsOldEvents(t *testing.T) {
	t.Parallel()
	w := NewWatch(watchFrom)
	for i := range maxEvents + 10 {
		s := sending(1)
		s.Flows[0].Key = strconv.Itoa(i)
		w.Add(watchFrom.Add(time.Second), s, nil)
	}
	if len(w.latest) > maxEvents {
		t.Errorf("%d last events", len(w.latest))
	}
}

func TestWatchWithoutFlows(t *testing.T) {
	t.Parallel()
	w, run := overnight()
	run(time.Minute, dante.Snapshot{}, nil)
	if r := w.Result(); r.Level != Unknown {
		t.Errorf("without flows there is nothing to measure: %+v", r)
	}
}
