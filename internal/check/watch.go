package check

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

const (
	maxGap       = 10 * time.Second // longer without a measurement is a gap
	sameIncident = time.Minute      // late packets again within this time are one event
	maxEvents    = 500
)

// Event is something that happened during a watch.
type Event struct {
	Time, End time.Time
	Level     Level
	Text      string
	Late      uint32        // late packets; zero for other events
	Peak      time.Duration // highest latency around the late packets
	Previous  time.Duration // since the previous one started
}

func (e Event) String() string {
	text := Clock(e.Time) + "  " + e.Text
	if e.Late > 0 {
		text += ": " + count(int(e.Late), "late packet", "late packets")
	}
	if e.Peak > 0 {
		text += ", latency up to " + Milliseconds(e.Peak)
	}
	if lasted := e.End.Sub(e.Time); lasted >= time.Second {
		text += ", duration " + Duration(lasted)
	}
	if e.Previous > 0 {
		text += ", " + Duration(e.Previous) + " after the previous such event started"
	}
	return text
}

// Clock writes a moment in the time zone of this PC.
func Clock(t time.Time) string { return t.Local().Format("2 Jan 15:04:05") }

// Watch remembers what happens while we keep listening.
type Watch struct {
	start, last time.Time // without monotonic clock: the time that the PC sleeps counts too
	resumed     time.Time // end of the last gap in the measurements
	missed      time.Duration
	now         dante.Snapshot
	late        map[string]uint32 // new late packets already seen, per flow
	events      []Event
	total       int   // also counts events that are no longer in the list
	worst       Level // the same
}

// NewWatch starts a watch.
func NewWatch(now time.Time) *Watch {
	now = now.Round(0)
	return &Watch{start: now, last: now, worst: Good, late: map[string]uint32{}}
}

// Add processes a new reading. It reports whether there is a new event.
func (w *Watch) Add(now time.Time, s dante.Snapshot) bool {
	now, before := now.Round(0), w.total
	gap := ""
	if step := now.Sub(w.last); step > maxGap {
		gap = "No measurements (sleep, high load or a clock change)"
	} else if s.ListenFailed {
		gap = s.Missing
	}
	if gap != "" {
		w.missed += now.Sub(w.last)
		w.resumed = now
		w.add(Event{Time: w.last, End: now, Text: gap})
	}
	w.last, w.now = now, s
	for _, f := range s.Flows {
		w.addLate(f, Bad, f.Name())
	}
	for _, f := range s.Others {
		w.addLate(f, Warning, "Other flow, "+f.Name())
	}
	// After a gap every device is silent for a moment: its messages are still on their way.
	if now.Sub(w.resumed) >= dante.Gone {
		w.addSilence("Dante on this PC", !s.Up && !s.Heard.IsZero(), s.Heard)
		for _, d := range s.Devices {
			w.addSilence(d.Name, d.Silent, d.Heard)
		}
	}
	return w.total > before
}

func (w *Watch) addLate(f dante.Flow, level Level, name string) {
	if late := f.NewLate - w.late[f.Key]; late > 0 {
		w.add(Event{Time: w.last, End: w.last, Level: level, Text: name, Late: late, Peak: f.Latency})
	}
	w.late[f.Key] = f.NewLate
}

func (w *Watch) addSilence(name string, silent bool, since time.Time) {
	if since.Before(w.resumed) {
		since = w.resumed // before that we could not have heard it
	}
	if silent {
		w.add(Event{Time: since.Round(0), End: w.last, Level: Warning, Text: "No status messages from " + name})
	}
}

// add adds an event, or makes the last one longer if it is still going on.
func (w *Watch) add(e Event) {
	for i := len(w.events) - 1; i >= 0; i-- {
		last := &w.events[i]
		if last.Text != e.Text {
			continue
		}
		if gap := e.Time.Sub(last.End); gap <= 0 || e.Late > 0 && gap < sameIncident {
			last.End, last.Late, last.Peak = e.End, last.Late+e.Late, max(last.Peak, e.Peak)
			return
		}
		e.Previous = e.Time.Sub(last.Time)
		break
	}
	w.total++
	w.worst = max(w.worst, e.Level)
	w.events = append(w.events, e)
	w.events = w.events[max(0, len(w.events)-maxEvents):]
}

// Events returns the events, oldest first.
func (w *Watch) Events() []Event {
	return slices.SortedStableFunc(slices.Values(w.events), func(a, b Event) int { return a.Time.Compare(b.Time) })
}

// Result sums up the watch.
func (w *Watch) Result() Result {
	r := Result{Name: "Events", Level: w.worst, Symptom: true, Events: w.Events(),
		About: "Late packets, 10 seconds or more without status messages, and gaps in the measurement. \"Other flow\" means no known link to this PC at that time. To find a cause, compare the times with Event Viewer (eventvwr.msc)."}
	total := w.last.Sub(w.start)
	r.Found = "Measured for " + Duration(total-w.missed)
	if w.missed >= time.Second {
		r.Found += " of " + Duration(total)
	}
	r.Found += ", " + count(w.total, "event", "events")
	if w.total > maxEvents {
		r.Found += fmt.Sprintf(" (only the last %d are kept)", maxEvents)
	}
	if w.now.Missing != "" {
		r.Level, r.Advice = max(r.Level, Unknown), w.now.Missing+"."
	}
	return r
}

// WriteWatch prints the events and the flows.
func WriteWatch(out io.Writer, events []Event, s dante.Snapshot) {
	flows := slices.Concat(s.Flows, s.Others)
	slices.SortFunc(flows, func(a, b dante.Flow) int { return strings.Compare(a.Name(), b.Name()) })
	fmt.Fprintln(out, "\nEvents:")
	for _, e := range events {
		fmt.Fprintln(out, "  "+e.String())
	}
	if len(events) == 0 {
		fmt.Fprintln(out, "  none")
	}
	fmt.Fprintln(out, "\nFlows:")
	for _, f := range flows {
		text := f.Name() + ": "
		if f.Peak > 0 {
			text += "peak latency " + Milliseconds(f.Peak)
			if f.Limit > 0 {
				text += " of " + Milliseconds(f.Limit)
			}
			text += " at " + Clock(f.PeakAt)
		} else {
			text += "no latency measured"
		}
		text += ", "
		if !f.Counted {
			text += "at least "
		}
		fmt.Fprintln(out, "  "+text+count(int(f.NewLate), "late packet", "late packets"))
	}
	if len(flows) == 0 {
		fmt.Fprintln(out, "  none")
	}
}
