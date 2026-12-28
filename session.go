package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// session runs the checks for the window, one at a time, and knows what the window shows.
type session struct {
	ctx     context.Context
	options options
	list    func() ([]dante.Adapter, error)

	mu       sync.Mutex
	adapters []dante.Adapter
	chosen   string             // name of the adapter to check
	cancel   context.CancelFunc // stops the check that runs
	done     chan struct{}      // closes when that check is over; nil if nothing runs
	stopping bool
	latest   examination
	problem  error
}

// serve shows the check in a window, until someone closes it.
func serve(ctx context.Context, o options, adapter string) error {
	s := &session{ctx: ctx, options: o, list: adapters, chosen: adapter}
	defer s.halt()
	if err := s.start(o); errors.Is(err, errNoAdapter) {
		s.choose("") // with another name, the user chooses from the list
	}
	return showWindow(s)
}

// choose selects the adapter for the next check.
func (s *session) choose(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chosen, s.problem = name, nil
}

// watchTime is a limit in case someone forgets it. Usually the user stops earlier.
const watchTime = 7 * 24 * time.Hour

func (o options) forWatch() options {
	o.watch, o.duration = true, watchTime
	return o
}

func (o options) forStress(phases []check.Phase, stopLate bool) options {
	o.phases, o.stopLate = phases, stopLate
	o.duration = min(o.duration, listenTime) // the user said that the PC is off air right now
	return o
}

// start begins a check of the chosen adapter, unless one is running.
func (s *session) start(o options) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return nil
	}
	if s.adapters, s.problem = s.list(); s.problem == nil {
		o.adapter, s.problem = pick(s.adapters, s.chosen)
	}
	if s.problem != nil {
		return s.problem
	}
	ctx, cancel := context.WithCancel(s.ctx)
	done, e := make(chan struct{}), begin(o)
	s.chosen, s.cancel, s.done, s.latest = o.adapter.Name, cancel, done, e
	go func() {
		defer close(done)
		defer cancel()
		err := examine(ctx, o, e, func(e examination) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.latest = e
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		s.done, s.stopping, s.problem = nil, false, err
		if !s.latest.Done { // it could not begin
			s.latest = examination{}
		}
	}()
	return nil
}

// stop ends the check soon, but does not wait for it.
func (s *session) stop() (done <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		s.stopping = true
		s.cancel()
	}
	return s.done
}

// halt stops the check and waits until it is over.
func (s *session) halt() {
	if done := s.stop(); done != nil {
		<-done
	}
}

// view is everything that the window shows.
type view struct {
	Adapters []dante.Adapter
	Chosen   int // the index of the chosen adapter; -1 is none
	Busy     bool
	Stopping bool
	Checked  bool // there are results for the chosen adapter, so it can have a watch or a stress test
	Banner   banner
	Rows     []row
	Flows    []string // to and from this PC
	Status   string
}

// row is one line in the list.
type row struct {
	Level                        check.Level
	Verdict, Name, Found, Detail string
}

type banner struct {
	Level       check.Level // unknown is gray
	Title, Text string
	Now, Max    int // progress; without Max there is no bar
}

func (s *session) view(now time.Time) view {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done == nil { // the list is locked while a check runs
		var err error
		if s.adapters, err = s.list(); err != nil {
			s.problem = err
		}
	}
	e := s.latest
	v := view{
		Adapters: s.adapters,
		Chosen:   slices.IndexFunc(s.adapters, func(a dante.Adapter) bool { return a.Name == s.chosen }),
		Busy:     s.done != nil, Stopping: s.stopping,
		Banner: bannerOf(e, s.problem, now), Status: statusOf(e),
	}
	if s.chosen != e.Adapter { // these results are about another adapter
		if s.problem == nil {
			v.Banner = banner{Title: "Not checked yet", Text: "Click Run check."}
		}
		if e.Adapter != "" {
			v.Status = "The last results are for adapter " + e.Adapter
		}
		return v
	}
	v.Checked = e.Done && !v.Busy
	v.Rows, v.Flows = rowsOf(e), flowsOf(e)
	return v
}

// rowsOf puts the results that need attention at the top.
func rowsOf(e examination) []row {
	var todo, fine []row
	for _, r := range e.Results {
		shown := rowOf(r)
		if !e.Listened && r.Live && r.Level == check.Unknown {
			shown.Verdict = "In progress"
		}
		if r.Level == check.Good {
			fine = append(fine, shown)
		} else {
			todo = append(todo, shown)
		}
	}
	slices.SortStableFunc(todo, func(a, b row) int { return cmp.Compare(b.Level, a.Level) })
	return slices.Concat(todo, stressRows(e), fine)
}

func stressRows(e examination) []row {
	var rows []row
	for i, phase := range e.Planned {
		var shown row
		switch {
		case i < len(e.Tested):
			shown = rowOf(e.Tested[i])
		case e.Done:
			continue
		case i == len(e.Tested):
			shown = row{Verdict: "In progress", Name: phase.Name, Found: "Takes " + check.Duration(phase.Length)}
		default:
			shown = row{Verdict: "Queued", Name: phase.Name}
		}
		shown.Name = "Stress test: " + shown.Name
		rows = append(rows, shown)
	}
	return rows
}

func rowOf(r check.Result) row {
	lines := []string{r.Name + ": " + r.Found}
	if r.Advice != "" {
		lines = append(lines, r.Advice)
	}
	for _, f := range r.Flows {
		if used := f.Used(); used != 0 {
			lines = append(lines, fmt.Sprintf("%s: %s to %s, %s of %s", check.Timing(f.NewLate, used, f.Counted),
				f.Sender, f.Receiver, check.Milliseconds(f.Peak), check.Milliseconds(f.Limit)))
		}
	}
	if len(r.Events) > 0 {
		lines[0] = r.Name                                                            // Found changes every second, and a new text scrolls back to the top
		for _, event := range slices.Backward(r.Events[max(0, len(r.Events)-20):]) { // the report has more
			lines = append(lines, event.String())
		}
	}
	if r.About != "" {
		lines = append(lines, "", r.About)
	}
	return row{Level: r.Level, Verdict: r.Level.String(), Name: r.Name, Found: r.Found, Detail: strings.Join(lines, "\n")}
}

// flowsOf names the flows to and from this PC.
func flowsOf(e examination) []string {
	var names []string
	for _, f := range e.Network.Flows {
		if name := f.Sender + " to " + f.Receiver; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func statusOf(e examination) string {
	switch {
	case e.Unsaved != "":
		return "Cannot save the report: " + e.Unsaved
	case e.Watch:
		return "Report: " + e.Report
	case !e.Ended.IsZero():
		return "Results for adapter " + e.Adapter + ", " + check.Clock(e.Started) + " to " + check.Clock(e.Ended)
	}
	return "dantecheck only reads and listens. It never changes a setting."
}

func bannerOf(e examination, problem error, now time.Time) banner {
	switch {
	case problem != nil:
		return banner{Level: check.Bad, Title: "Error", Text: check.Sentence(strings.TrimSuffix(problem.Error(), ".")) + "."}
	case e.Adapter == "":
		return banner{Title: "Choose the network adapter used for Dante", Text: "Then click Run check."}
	case !e.Done && e.Watch:
		b := banner{Title: "Watch running", Text: "Started " + check.Clock(e.Started) + ". Click Stop to end the watch."}
		if i := slices.IndexFunc(e.Results, func(r check.Result) bool { return r.Flows != nil }); i >= 0 {
			b.Text += " " + e.Results[i].Found + "."
			if e.Results[i].Level == check.Bad {
				b.Level = check.Bad
			}
		}
		return b
	case !e.Done && !e.Listened:
		length, left := e.Until.Sub(e.Started), max(0, e.Until.Sub(now)).Round(time.Second)
		return banner{Title: "Listening to the Dante network", Text: check.Duration(left) + " left.",
			Now: int((length - left) / time.Second), Max: int(length / time.Second)}
	case !e.Done:
		return banner{Title: "Stress test running", Text: fmt.Sprintf("Phase %d of %d. Click Stop to end the test.", min(len(e.Tested)+1, len(e.Planned)), len(e.Planned)),
			Now: len(e.Tested), Max: len(e.Planned)}
	}
	return verdictOf(e)
}

// verdictOf sums up a check that is done.
func verdictOf(e examination) banner {
	all := e.all()
	late, names, causes := false, map[check.Level][]string{}, map[check.Level][]string{}
	for _, r := range all {
		names[r.Level] = append(names[r.Level], r.Name)
		if late = late || r.Symptom && r.Level == check.Bad; !r.Symptom {
			causes[r.Level] = append(causes[r.Level], r.Name)
		}
	}
	toFix := slices.Concat(causes[check.Bad], causes[check.Warning])
	first := "Fix first: " + strings.Join(toFix, ", ") + "."
	b := banner{Level: check.Good, Title: "All checks OK", Text: "No problems found."}
	worst := check.Worst(all)
	switch {
	case late && len(toFix) > 0:
		b.Level, b.Title, b.Text = check.Bad, "Latency too high", first+" Then test again."
	case late:
		b.Level, b.Title, b.Text = check.Bad, "Latency too high", "No other check shows a cause. Compare the times in a watch report with Event Viewer (eventvwr.msc)."
	case worst == check.Bad:
		b.Level, b.Title, b.Text = check.Bad, "Problems found", first
	case worst == check.Warning:
		b.Level, b.Title, b.Text = check.Warning, "Warnings found", "Look at: "+strings.Join(names[check.Warning], ", ")+"."
	case worst == check.Unknown:
		b.Level, b.Title, b.Text = check.Unknown, "Some results are unknown", fmt.Sprintf("Unknown: %d. The rest is OK.", len(names[check.Unknown]))
	}
	if e.Stopped && !e.Watch { // a watch always ends this way
		b.Text = "These are the results so far. " + b.Text
		if worst < check.Warning {
			b.Level, b.Title = check.Unknown, "Stopped"
		}
	}
	return b
}
