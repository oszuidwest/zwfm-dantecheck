package check

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

const (
	maxGap       = 10 * time.Second // longer without a measurement is a gap
	sameIncident = time.Minute      // late packets this close together are one event
	maxEvents    = 500
)

// Event is something that happened during a watch.
type Event struct {
	Time     time.Time
	End      time.Time // zero as long as it lasts
	Level    Level
	Text     string
	Late     uint32        // late packets; zero for other events
	Peak     time.Duration // highest latency around the late packets
	Previous time.Duration // since the previous one on this flow started
}

func (e Event) String() string {
	text := Clock(e.Time) + "  " + e.Text
	switch {
	case e.Late > 0:
		text += ": " + count(int(e.Late), "late packet", "late packets")
		if e.Peak > 0 {
			text += ", latency up to " + Milliseconds(e.Peak)
		}
		if lasted := e.End.Sub(e.Time); lasted >= time.Second {
			text += ", over " + Duration(lasted)
		}
		if e.Previous > 0 {
			text += ", " + Duration(e.Previous) + " after the previous one started"
		}
	case e.End.IsZero():
		text += ", still going on"
	default:
		text += ", for " + Duration(e.End.Sub(e.Time))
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
	flows       []dante.Flow      // as last measured
	late        map[string]uint32 // new late packets already seen, per flow
	latest      map[string]*Event // the last event of a flow, a device, or listening itself
	events      []*Event
	dropped     int
	worst       Level // also of events that are no longer in the list
	changed     bool
}

// NewWatch starts a watch.
func NewWatch(now time.Time) *Watch {
	now = now.Round(0)
	return &Watch{start: now, last: now, worst: Good, late: map[string]uint32{}, latest: map[string]*Event{}}
}

// Add processes a new reading. It reports whether an event started or ended.
func (w *Watch) Add(now time.Time, s dante.Snapshot, err error) bool {
	now, w.changed = now.Round(0), false
	step := now.Sub(w.last)
	if step > maxGap || err != nil {
		w.missed += step
		for key, e := range w.latest {
			if e.End.IsZero() && (step > maxGap || key != "listen") {
				e.End = w.last // what happens while we cannot hear it is not known
			}
		}
	}
	if step > maxGap {
		w.resumed = now
		w.add("", Event{Time: w.last, End: now, Text: "No measurements: this PC was asleep or too busy, or its clock changed"})
	}
	w.last = now
	problem := ""
	if err != nil {
		problem = Sentence(err.Error())
	}
	w.during("listen", problem, Unknown, now, now)
	if err != nil {
		w.resumed = now
		for i := range w.flows {
			w.flows[i].Counted = false
		}
		return w.changed
	}

	w.flows = slices.Concat(s.Flows, s.Others)
	for i, f := range w.flows {
		if i < len(s.Flows) {
			w.addLate(now, f, Bad, "")
		} else {
			w.addLate(now, f, Warning, "Other flow, ")
		}
	}
	// After a gap every device is silent for a moment: its messages are still on their way.
	if now.Sub(w.resumed) < dante.Gone {
		return w.changed
	}
	if !s.Heard.IsZero() {
		w.silence("this", "This PC", !s.Up, s.Heard, now)
	}
	for _, d := range s.Devices {
		w.silence(d.ID, d.Name, d.Silent, d.Heard, now)
	}
	return w.changed
}

func (w *Watch) addLate(now time.Time, f dante.Flow, level Level, prefix string) {
	added := f.NewLate - w.late[f.Key]
	w.late[f.Key] = f.NewLate
	key := "late " + f.Key
	e := Event{Time: now, End: now, Level: level, Text: prefix + f.Name(), Late: added, Peak: f.Latency}
	if last := w.latest[key]; last != nil {
		recent := now.Sub(last.End) < sameIncident
		// At first it is not known who the sender is, or that it is this PC. Later, another device
		// can use the same flow number.
		learned := strings.Contains(last.Text, dante.UnknownSender) || level == Bad && strings.HasSuffix(last.Text, f.Name())
		if f.Sender != dante.UnknownSender && (recent || learned) {
			last.Level, last.Text = e.Level, e.Text
			w.raise(e.Level)
		}
		if recent {
			if added > 0 {
				last.End, last.Late, last.Peak = now, last.Late+added, max(last.Peak, e.Peak)
			}
			return
		}
		e.Previous = now.Sub(last.Time)
	}
	if added > 0 {
		w.add(key, e)
	}
}

func (w *Watch) silence(id, name string, silent bool, heard, now time.Time) {
	text := ""
	if silent {
		text = name + " sent no Dante status messages"
	}
	begin := heard.Round(0)
	if begin.Before(w.resumed) {
		begin = w.resumed // before that we could not have heard it
	}
	w.during("silent "+id, text, Warning, begin, now)
}

// during tracks something that lasts a while. An empty text means that it is over.
func (w *Watch) during(key, text string, level Level, begin, now time.Time) {
	last := w.latest[key]
	busy := last != nil && last.End.IsZero()
	switch {
	case text != "" && !busy:
		w.add(key, Event{Time: begin, Level: level, Text: text})
	case text == "" && busy:
		last.End, w.changed = now, true
	}
}

func (w *Watch) raise(level Level) {
	if level.weight() > w.worst.weight() {
		w.worst = level
	}
}

func (w *Watch) add(key string, e Event) {
	w.raise(e.Level)
	w.latest[key], w.changed = &e, true
	if w.events = append(w.events, &e); len(w.events) > maxEvents {
		maps.DeleteFunc(w.latest, func(_ string, e *Event) bool { return e == w.events[0] })
		w.events = slices.Delete(w.events, 0, 1)
		w.dropped++
	}
}

// Events returns the events, oldest first.
func (w *Watch) Events() []Event {
	all := make([]Event, len(w.events))
	for i, e := range w.events {
		all[i] = *e
	}
	slices.SortStableFunc(all, func(a, b Event) int { return a.Time.Compare(b.Time) })
	return all
}

// Flows returns all flows, those of this PC and those of others.
func (w *Watch) Flows() []dante.Flow {
	return slices.SortedFunc(slices.Values(w.flows), func(a, b dante.Flow) int { return strings.Compare(a.Name(), b.Name()) })
}

// Result sums up the watch.
func (w *Watch) Result() Result {
	r := Result{Group: "Watch", Name: "Events", Level: w.worst,
		About: "What happened while dantecheck kept listening. A cause often shows in the times: compare them with Event Viewer (eventvwr.msc)."}
	total := w.last.Sub(w.start)
	r.Found = "Measured for " + Duration(total-w.missed)
	if w.missed >= time.Second {
		r.Found += " of " + Duration(total)
	}
	r.Found += ", " + count(w.dropped+len(w.events), "event", "events")
	if w.dropped > 0 {
		r.Found += fmt.Sprintf(" (the last %d are listed)", maxEvents)
	}
	switch {
	case len(w.flows) == 0:
		r.Advice = "No audio flows heard, so there was nothing to measure."
	case slices.ContainsFunc(w.flows, func(f dante.Flow) bool { return !f.Counted }):
		r.Advice = "Not every flow has a recent count of late packets."
	}
	if r.Advice != "" && r.Level == Good {
		r.Level = Unknown
	}
	return r
}

// WriteWatch prints the events and the flows.
func WriteWatch(out io.Writer, events []Event, flows []dante.Flow) {
	fmt.Fprintln(out, "\nEvents:")
	for _, e := range events {
		fmt.Fprintln(out, "  "+e.String())
	}
	if len(events) == 0 {
		fmt.Fprintln(out, "  none")
	}
	fmt.Fprintln(out, "\nAudio flows:")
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
