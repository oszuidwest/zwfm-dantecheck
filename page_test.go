package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// browse returns a page, and a function that requests it or submits a form.
func browse(t *testing.T, o options) (*page, func(path string, form url.Values) (int, string)) {
	t.Helper()
	p := &page{ctx: t.Context(), options: o, adapters: func() ([]dante.Adapter, error) { return []dante.Adapter{o.adapter}, nil }}
	server := httptest.NewServer(p.handler())
	t.Cleanup(func() { server.Close(); p.halt() })
	p.host = strings.TrimPrefix(server.URL, "http://")
	return p, func(path string, form url.Values) (int, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		if form != nil {
			r, err = http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		text, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(text)
	}
}

func contains(t *testing.T, text string, wanted ...string) {
	t.Helper()
	for _, want := range wanted {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in\n%s", want, text)
		}
	}
}

func TestPage(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.phases = []check.Phase{{Name: "Quiet", Length: time.Second}}
	_, get := browse(t, o)

	_, text := get("/", nil)
	contains(t, text, "Choose the network adapter", `<option value="`+o.adapter.Name+`"`)

	if code, _ := get("/start", url.Values{"adapter": {o.adapter.Name}, "stress": {"yes"}}); code != http.StatusBadRequest {
		t.Errorf("a stress test without the checkbox gave %d", code)
	}
	form := url.Values{"adapter": {o.adapter.Name}}
	_, text = get("/start", form)
	contains(t, text, "Listening to the Dante network", "data-busy", "Stop")

	text = finished(t, get)
	contains(t, text, "Other flow, ", " to MIXER, flow 1: ", "<h2>Network adapter</h2>", "<h2>Dante</h2>", " to ", `class="meter`, `aria-label="About Latency"`, "Run again", "Start watch", "Start stress test", "Audio that may drop out during the test: <b>", "MIXER to STUDIO-PC")
	if strings.Contains(text, "Quiet") {
		t.Error("the stress test ran without a request")
	}

	form.Set("stress", "yes")
	form.Set("off-air", "yes")
	get("/start", form)
	contains(t, finished(t, get), "<h2>Stress test</h2>", `data-name="Quiet"`)
}

// finished waits until the check is done and returns the page.
func finished(t *testing.T, get func(string, url.Values) (int, string)) string {
	t.Helper()
	for range 300 {
		if _, text := get("/", nil); !strings.Contains(text, "data-busy") {
			return text
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the check does not finish")
	return ""
}

func TestPageStops(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.duration = time.Hour
	p, get := browse(t, o)
	get("/start", url.Values{"adapter": {o.adapter.Name}})
	_, text := get("/stop", url.Values{})
	contains(t, text, "<h1>Stopped</h1>", "Run again")
	_, text = get("/start", url.Values{"adapter": {"does not exist"}})
	contains(t, text, "The check failed", "does not exist")

	if err := p.start(o.adapter.Name, task{stress: true}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if length := p.latest.Until.Sub(p.latest.Started); length != listenTime {
		t.Errorf("the stress test only starts after %s, long after the checkbox", length)
	}
}

func TestPageWatches(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.reports = filepath.Join(t.TempDir(), "dantecheck")
	_, get := browse(t, o)
	get("/start", url.Values{"adapter": {o.adapter.Name}, "watch": {"yes"}})
	var text string
	for range 100 { // until this PC and its flows are known
		if _, text = get("/", nil); strings.Contains(text, "MIXER to STUDIO-PC") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	contains(t, text, "Watching the Dante network", "No late packets reported on flows to or from this PC", `data-busy="2000"`, "Report: "+o.reports)
	_, text = get("/stop", url.Values{})
	contains(t, text, "<h2>Watch</h2>", "Measured for", "Start watch")
	if strings.Contains(text, "<h1>Stopped</h1>") {
		t.Error("a watch should end with a normal verdict")
	}
	files, err := filepath.Glob(filepath.Join(o.reports, "*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%q, %v", files, err)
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

func TestPageWatchCannotSave(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.reports = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(o.reports, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, get := browse(t, o)
	get("/start", url.Values{"adapter": {o.adapter.Name}, "watch": {"yes"}})
	time.Sleep(3 * refreshEvery)
	_, text := get("/stop", url.Values{})
	contains(t, text, "The report could not be saved: ", "Measured for")
}

func TestPageWaitsForNetwork(t *testing.T) {
	t.Parallel()
	for _, listened := range []bool{false, true} {
		p := page{latest: examination{Adapter: "Dante", Listened: listened, Results: check.Judge(check.Facts{})}}
		var waiting []string
		for _, g := range p.view(nil, time.Now()).Groups {
			for _, r := range g.Rows {
				if r.Class == "wait" {
					waiting = append(waiting, r.Name)
				}
			}
		}
		if got := strings.Join(waiting, " "); listened && got != "" || !listened && got != "Dante devices Latency" {
			t.Errorf("listened %v, in progress: %q", listened, got)
		}
	}
}

func TestPageRefusesStrangers(t *testing.T) {
	t.Parallel()
	p := page{host: "127.0.0.1:1234"}
	for name, change := range map[string]func(*http.Request){
		"other name":    func(r *http.Request) { r.Host = "stranger.example" },
		"other website": func(r *http.Request) { r.Header.Set("Origin", "http://stranger.example") },
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/stop", nil)
		r.Host = p.host
		change(r)
		w := httptest.NewRecorder()
		if p.handler().ServeHTTP(w, r); w.Code < 400 {
			t.Errorf("%s gave %d", name, w.Code)
		}
	}
}

func TestBanner(t *testing.T) {
	t.Parallel()
	result := func(name string, level check.Level) check.Result { return check.Result{Name: name, Level: level} }
	good, slow, broken := result("Address", check.Good), result("Power plan", check.Warning), result("Link speed", check.Bad)
	for _, c := range []struct {
		e           examination
		class, text string
	}{
		{examination{Done: true, Results: []check.Result{good}}, "ok", "No problems found"},
		{examination{Done: true, Results: []check.Result{good, slow}}, "warning", "Check: Power plan."},
		{examination{Done: true, Results: []check.Result{slow, broken}}, "critical", "Fix first: Link speed."},
		{examination{Done: true, Results: []check.Result{good}, Tested: []check.Result{broken, broken}}, "critical", "Link speed and Link speed"},
		{examination{Done: true, Results: []check.Result{good, result("Driver", check.Unknown)}}, "", "Unknown: Driver."},
		{examination{Done: true, Stopped: true, Results: []check.Result{good, slow}}, "", "results so far"},
		{examination{Done: true, Stopped: true, Watch: true, Results: []check.Result{result("Events", check.Bad), broken}}, "critical", "Fix first: Link speed."},
		{examination{Done: true, Stopped: true, Watch: true, Results: []check.Result{result("Events", check.Warning), good}}, "warning", "Check: Events."},
		{examination{Done: true, Events: []check.Event{{}}, Results: []check.Result{result("Events", check.Bad), broken}}, "critical", "Fix first: Link speed."},
		{examination{Watch: true, Results: []check.Result{slow}}, "", "No audio flows to or from this PC heard yet"},
		{examination{Watch: true, Results: []check.Result{slow, {Name: "Latency", Flows: []dante.Flow{{}}}}}, "", "No late packets reported on flows to or from this PC"},
		{examination{Watch: true, Results: []check.Result{broken}}, "critical", "Late packets were reported"},
	} {
		c.e.Adapter = "Dante"
		if b := bannerOf(c.e, "", time.Now()); b.Class != c.class || !strings.Contains(b.Text, c.text) {
			t.Errorf("%+v gave %+v", c.e, b)
		}
	}
}

func TestMeters(t *testing.T) {
	t.Parallel()
	ms := time.Millisecond
	got := metersOf([]dante.Flow{
		{Sender: "A", Receiver: "B", Counted: true, Peak: 2900 * time.Microsecond, Limit: 10 * ms},
		{Peak: 5 * ms, Limit: 10 * ms}, {Peak: 12 * ms, Limit: 10 * ms}, {Peak: ms, Limit: 10 * ms, NewLate: 1},
		{Peak: ms, Limit: 10 * ms}, {Peak: ms}, // setting not known yet
	})
	want := []meter{{Percent: 29, Class: "ok"}, {Percent: 50, Class: "warning"}, {Percent: 100, Class: "critical"}, {Percent: 10, Class: "critical"}, {Percent: 10, Class: "unknown"}}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i].Percent != want[i].Percent || got[i].Class != want[i].Class {
			t.Errorf("%+v, want %+v", got[i], want[i])
		}
	}
	if got[0].Name != "A to B" {
		t.Errorf("name %q", got[0].Name)
	}
}
