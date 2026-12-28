package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// open returns the session of a window that just opened, with the simulated adapter.
func open(t *testing.T, o options) *session {
	t.Helper()
	s := &session{ctx: t.Context(), options: o, chosen: o.adapter.Name, list: func() ([]dante.Adapter, error) { return []dante.Adapter{o.adapter}, nil }}
	t.Cleanup(s.halt)
	return s
}

// start begins a check, which must work.
func start(t *testing.T, s *session, o options) {
	t.Helper()
	if err := s.start(o); err != nil {
		t.Fatal(err)
	}
}

// wait returns the view as soon as it is as wanted.
func wait(t *testing.T, s *session, wanted func(view) bool) view {
	t.Helper()
	for range 300 {
		if v := s.view(); wanted(v) {
			return v
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("waited too long\n%s", text(s.view()))
	return view{}
}

func over(v view) bool { return !v.Busy }

// text returns everything that someone can read in the window.
func text(v view) string {
	lines := []string{v.Banner.Title, v.Banner.Text, v.Status}
	for _, r := range v.Rows {
		lines = append(lines, r.Verdict+" | "+r.Name+" | "+r.Found, r.Detail)
	}
	return strings.Join(lines, "\n")
}

func contains(t *testing.T, text string, wanted ...string) {
	t.Helper()
	for _, want := range wanted {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
}

func TestSession(t *testing.T) {
	t.Parallel()
	o := studio(t)
	s := open(t, o)
	if v := s.view(); v.Banner.Title != "Not checked yet" || v.Chosen != 0 || v.Checked {
		t.Errorf("before the first check: %+v", v)
	}
	start(t, s, o)
	if v := s.view(); !v.Busy || v.Checked || v.Banner.Title != "Listening to the Dante network" {
		t.Errorf("at the start: %+v", v)
	}
	v := wait(t, s, over)
	contains(t, text(v), "Other flow, ", " to MIXER, flow 1: ", " | Adapter type | ", "MIXER to STUDIO-PC, ", " of 4.0 ms", ". Results for adapter "+o.adapter.Name)
	if !v.Checked || !slices.Contains(v.Flows, "MIXER to STUDIO-PC") {
		t.Errorf("after a check: %+v", v)
	}
	if strings.Contains(text(v), "Stress test") {
		t.Error("the stress test ran without a request")
	}

	start(t, s, o.forStress([]check.Phase{{Name: "Quiet", Length: time.Second}}, true))
	contains(t, text(wait(t, s, over)), " | Stress test: Quiet | ")
}

func TestSessionStops(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.duration = time.Hour
	s := open(t, o)
	start(t, s, o)
	s.stop()
	if v := s.view(); v.Busy && !v.Stopping {
		t.Error("the window does not know that the check stops")
	}
	contains(t, text(wait(t, s, over)), "These are the results so far.")
	if length := o.forStress(nil, true).duration; length != listenTime {
		t.Errorf("the stress test only starts after %s, long after the question", length)
	}
}

func TestSessionWatches(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.reports = filepath.Join(t.TempDir(), "dantecheck")
	s := open(t, o)
	start(t, s, o.forWatch())
	running := wait(t, s, func(v view) bool { return strings.Contains(v.Banner.Text, "3 flows. Peak latency up to 42%") }) // this PC and its flows are known
	s.halt()
	v := s.view()
	contains(t, text(v), " | Events | Measured for")
	if v.Banner.Title == "Stopped" {
		t.Error("a watch should end with a normal verdict")
	}
	files, err := filepath.Glob(filepath.Join(o.reports, "*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%q, %v", files, err)
	}
	want := "Report: " + files[0]
	times := check.Clock(s.latest.Started) + " to " + check.Clock(s.latest.Ended) + ". "
	if running.Banner.Title != "Watch running" || running.Status != want || v.Status != times+want {
		t.Errorf("title %q, status %q then %q, want %q", running.Banner.Title, running.Status, v.Status, times+want)
	}
	saved, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(saved), "adapter "+o.adapter.Name, "Events:\n", "Other flow, ", " to MIXER, flow 1: ", "MIXER to STUDIO-PC, flow", "peak latency")
}

// A link that someone prepared must not make the report land somewhere else.
func TestSaveFollowsNoLinks(t *testing.T) {
	t.Parallel()
	dir, other := t.TempDir(), t.TempDir()
	target := filepath.Join(other, "of-someone-else")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	reports := filepath.Join(dir, "dantecheck")
	if err := os.Symlink(other, reports); err != nil {
		t.Skip(err) // Windows does not allow this for everyone
	}
	if err := save(examination{Report: filepath.Join(reports, "watch.txt")}); err == nil {
		t.Error("the folder links to a place outside")
	}
	if err := errors.Join(os.Remove(reports), os.Mkdir(reports, 0o700), os.Symlink(target, filepath.Join(reports, "watch.txt.new"))); err != nil {
		t.Fatal(err)
	}
	if err := save(examination{Report: filepath.Join(reports, "watch.txt")}); err != nil {
		t.Error(err)
	}
	if old, err := os.ReadFile(target); err != nil || string(old) != "old" {
		t.Errorf("the file of someone else has changed: %q, %v", old, err)
	}
}

func TestSessionCannotSave(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.reports = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(o.reports, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := open(t, o)
	start(t, s, o.forWatch())
	running := wait(t, s, func(v view) bool { return strings.HasPrefix(v.Status, "Cannot save the report: ") })
	contains(t, running.Banner.Title, "Watch running")
	s.halt()
	contains(t, text(s.view()), check.Clock(s.latest.Ended)+". Cannot save the report: ", "Measured for")
}

// The results must never seem to be about another adapter.
func TestSessionAdapters(t *testing.T) {
	t.Parallel()
	dante1, wifi := dante.Adapter{}, dante.Adapter{}
	dante1.Name, wifi.Name = "Dante", "Wi-Fi"
	now := []dante.Adapter{dante1, wifi}
	s := &session{ctx: t.Context(), list: func() ([]dante.Adapter, error) { return now, nil },
		chosen: "Dante", latest: examination{Adapter: "Dante", Done: true, Results: []check.Result{{Name: "Driver"}}}}
	expect := func(when string, chosen, rows int, checked bool, title string) {
		t.Helper()
		if v := s.view(); v.Chosen != chosen || len(v.Rows) != rows || v.Checked != checked || v.Banner.Title != title {
			t.Errorf("%s: %+v", when, v)
		}
	}
	expect("after a check", 0, 1, true, "Some results are unknown")
	s.choose("Wi-Fi")
	expect("another adapter", 1, 0, false, "Not checked yet")
	s.choose("Dante")
	expect("back again", 0, 1, true, "Some results are unknown")
	now = now[1:]
	expect("adapter gone", -1, 1, true, "Some results are unknown")
	if err := s.start(options{}); !errors.Is(err, errNoAdapter) {
		t.Errorf("started without the adapter: %v", err)
	}
	expect("start without the adapter", -1, 1, true, "Error")
	s.choose("Wi-Fi")
	expect("the error is over", 0, 0, false, "Not checked yet")
}

// Without a hardware address, a check ends before there is any result.
func TestSessionCannotBegin(t *testing.T) {
	t.Parallel()
	s := open(t, options{adapter: dante.Adapter{Interface: net.Interface{Name: "Tunnel"}}})
	start(t, s, s.options)
	if v := wait(t, s, over); v.Checked || v.Banner.Title != "Error" {
		t.Errorf("a watch or stress test cannot begin either: %+v", v)
	}
	s.choose("Tunnel")
	if v := s.view(); v.Banner.Title != "Not checked yet" {
		t.Errorf("there are no results: %+v", v)
	}
}

func TestRowsWaitForNetwork(t *testing.T) {
	t.Parallel()
	results := check.Judge(check.Facts{Network: check.From(dante.Snapshot{}, nil)})
	for _, listened := range []bool{false, true} {
		var waiting []string
		for _, r := range rowsOf(examination{Listened: listened, Results: results}) {
			if r.Name == "Dante devices" && strings.Contains(r.Detail, "check the cable") != listened {
				t.Errorf("listened %v, detail: %q", listened, r.Detail)
			}
			if r.Verdict == "In progress" {
				waiting = append(waiting, r.Name)
			}
		}
		if got := strings.Join(waiting, " "); listened && got != "" || !listened && got != "Dante devices Latency" {
			t.Errorf("listened %v, in progress: %q", listened, got)
		}
	}
}

func TestRows(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	e := examination{
		Results: []check.Result{
			{Name: "Good", Level: check.Good}, {Name: "Odd"}, {Name: "Slow", Level: check.Warning},
			{Name: "Bad", Level: check.Bad, Found: "found", Advice: "advice", About: "about", Flows: []dante.Flow{
				{Sender: "A", Receiver: "B", Number: 1, Counted: true, Peak: 2900 * time.Microsecond, Limit: 10 * ms, Late: 7}, // late before this check
				{Sender: "A", Receiver: "B", Number: 2, Peak: 12 * ms, Limit: 10 * ms},
				{Sender: "A", Receiver: "B", Number: 3, Peak: 5 * ms, Limit: 10 * ms},
				{Sender: "C", Receiver: "A", Number: 1, Peak: ms, Limit: 10 * ms, Late: 1, NewLate: 1},
				{Sender: "C", Receiver: "A", Number: 2, Peak: ms, Limit: 10 * ms}, // not counted all the time
				{Sender: "C", Receiver: "A", Number: 3, Peak: ms},                 // setting not known yet
			}},
		},
		Planned: []check.Phase{{Name: "One"}, {Name: "Two", Length: time.Second}, {Name: "Three"}},
		Tested:  []check.Result{{Name: "One", Level: check.Good}},
	}
	rows := rowsOf(e)
	var got []string
	for _, r := range rows {
		got = append(got, r.Verdict+" "+r.Name)
	}
	want := []string{"Problem Bad", "Warning Slow", "Unknown Odd", "OK Stress test: One", "In progress Stress test: Two", "Queued Stress test: Three", "OK Good"}
	if !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if want := "Bad: found\nadvice\n" +
		"OK: A to B, flow 1, 2.9 ms of 10.0 ms\n" +
		"Problem: A to B, flow 2, 12.0 ms of 10.0 ms\n" +
		"Warning: A to B, flow 3, 5.0 ms of 10.0 ms\n" +
		"Problem: C to A, flow 1, 1.0 ms of 10.0 ms\n" +
		"Unknown: C to A, flow 2, 1.0 ms of 10.0 ms\n\nabout"; rows[0].Detail != want {
		t.Errorf("%q, want %q", rows[0].Detail, want)
	}
	e.Done = true
	if rows := rowsOf(e); len(rows) != 5 {
		t.Errorf("phases that never ran are still there: %+v", rows)
	}
	watched := rowOf(check.Result{Name: "Events", Found: "Measured for 5 s", Events: []check.Event{{Text: "first"}, {Text: "last"}}})
	if first, last := strings.Index(watched.Detail, "first"), strings.Index(watched.Detail, "last"); last < 0 || last > first || strings.Contains(watched.Detail, "Measured") {
		t.Errorf("the newest event comes first, without the time that runs: %q", watched.Detail)
	}
}

func TestBanner(t *testing.T) {
	t.Parallel()
	result := func(name string, level check.Level) check.Result { return check.Result{Name: name, Level: level} }
	good, slow, broken := result("Address", check.Good), result("Power plan", check.Warning), result("Link speed", check.Bad)
	late, calm := check.Result{Name: "Latency", Level: check.Bad, Symptom: true}, check.Result{Name: "Idle", Level: check.Good, Symptom: true}
	for _, c := range []struct {
		e     examination
		level check.Level
		text  string
	}{
		{examination{Done: true, Results: []check.Result{good}}, check.Good, "No problems found"},
		{examination{Done: true, Results: []check.Result{good, slow}}, check.Warning, "Warnings found: Look at: Power plan."},
		{examination{Done: true, Results: []check.Result{slow, broken, result("Driver", check.Bad)}}, check.Bad, "Problems found: Fix first: Link speed, Driver, Power plan."},
		{examination{Done: true, Results: []check.Result{good}, Tested: []check.Result{{Name: "Overload", Level: check.Warning, Symptom: true}, {Name: "Memory", Level: check.Warning, Symptom: true}}}, check.Warning, "Look at: Overload, Memory."},
		{examination{Done: true, Results: []check.Result{slow, broken, result("Sleep", check.Warning), late}}, check.Bad, "Fix first: Link speed, Power plan, Sleep. Then"},
		{examination{Done: true, Results: []check.Result{good}, Tested: []check.Result{calm, late, calm}}, check.Bad, "No other check shows a cause"},
		{examination{Done: true, Results: []check.Result{good, result("Driver", check.Unknown), result("Sleep", check.Unknown)}}, check.Unknown, "Unknown: 2."},
		{examination{Done: true, Stopped: true, Results: []check.Result{good}}, check.Unknown, "Stopped: These are the results so far. No problems found"},
		{examination{Done: true, Stopped: true, Results: []check.Result{good, result("Driver", check.Unknown)}}, check.Unknown, "Stopped: These are the results so far. Unknown: 1."},
		{examination{Done: true, Stopped: true, Results: []check.Result{good, slow}}, check.Warning, "Warnings found: These are the results so far. Look at"},
		{examination{Done: true, Stopped: true, Watch: true, Results: []check.Result{result("Events", check.Warning), good}}, check.Warning, "Warnings found: Look at: Events."},
		{examination{Listened: true}, check.Unknown, "Listening to the Dante network"},
		{examination{Listened: true, Planned: []check.Phase{{Name: "Idle"}}}, check.Unknown, "Stress test running: Phase 1 of 1."},
		{examination{Watch: true, Results: []check.Result{broken}}, check.Unknown, "Click Stop"},
		{examination{Watch: true, Results: []check.Result{{Level: check.Bad, Found: "2 late", Flows: []dante.Flow{{}}}}}, check.Bad, "2 late."},
	} {
		c.e.Adapter = "Dante"
		if b := bannerOf(c.e, nil, time.Now()); b.Level != c.level || !strings.Contains(b.Title+": "+b.Text, c.text) {
			t.Errorf("%+v gave %+v", c.e, b)
		}
	}
}
