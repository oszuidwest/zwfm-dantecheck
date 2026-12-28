package main

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

//go:embed static page.html
var assets embed.FS

var pageTemplate = template.Must(template.New("page.html").Funcs(template.FuncMap{"clock": check.Clock}).ParseFS(assets, "page.html"))

// page shows the check. It can only be opened on this PC.
type page struct {
	ctx      context.Context
	options  options
	phases   []check.Phase // of the stress test
	adapters func() ([]dante.Adapter, error)
	host     string // what the browser calls us

	mu      sync.Mutex
	stop    func() // stops the check and waits until it is done; nil if nothing runs
	latest  examination
	problem string
}

// serve shows the check in a window, until someone closes it or ctx stops.
func serve(ctx context.Context, o options, adapter string) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("open a local port: %w", err)
	}
	p := &page{ctx: ctx, options: o, phases: check.Phases(), adapters: adapters, host: l.Addr().String()}
	defer p.halt()
	if err := p.start(adapter, o); !errors.Is(err, errNoAdapter) { // with another name, the user chooses from the list
		p.fail(err)
	}
	server := &http.Server{Handler: p.handler(), ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	defer func() { _ = server.Close() }()
	go func() { _ = server.Serve(l) }()
	return showWindow(ctx, "http://"+p.host+"/", p.halt)
}

func (p *page) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", p.show)
	mux.HandleFunc("POST /start", func(w http.ResponseWriter, r *http.Request) {
		asked := func(name string) bool { return r.PostFormValue(name) != "" }
		o := p.options // everything starts with the normal check
		switch {
		case asked("stress") && !asked("off-air"):
			http.Error(w, "First confirm that this PC is off air and not recording.", http.StatusBadRequest)
			return
		case asked("stress"):
			o.phases, o.stopLate = p.phases, asked("stop-late")
			o.duration = min(o.duration, listenTime) // the off-air checkbox is about right now
		case asked("watch"):
			o.watch, o.duration = true, watchTime
		}
		p.fail(p.start(r.PostFormValue("adapter"), o))
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		p.halt()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.Handle("GET /static/", http.FileServerFS(assets))
	return p.protect(mux)
}

// protect keeps other websites out. They can point their own name to our address, or send a form.
func (p *page) protect(next http.Handler) http.Handler {
	next = http.NewCrossOriginProtection().Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != p.host {
			http.Error(w, "Unknown host name.", http.StatusMisdirectedRequest)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// watchTime is a limit in case someone forgets it. Usually the user stops earlier.
const watchTime = 7 * 24 * time.Hour

// start begins a check, unless one is running.
func (p *page) start(name string, o options) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		return nil
	}
	p.latest = examination{} // if this fails, the old results are of another adapter
	all, err := p.adapters()
	if err != nil {
		return err
	}
	if o.adapter, err = pick(all, name); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(p.ctx)
	done := make(chan struct{})
	p.stop, p.problem = func() { stop(); <-done }, ""
	e := begin(o)
	p.latest = e
	go func() {
		defer close(done)
		err := examine(ctx, o, e, func(e examination) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.latest = e
		})
		stop()
		p.fail(err)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.stop, p.latest.Done = nil, true
	}()
	return nil
}

// halt stops the check and waits until it is done.
func (p *page) halt() {
	p.mu.Lock()
	stop := p.stop
	p.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (p *page) fail(err error) {
	if err != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.problem = err.Error()
	}
}

func (p *page) show(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	var all []dante.Adapter
	if p.stop == nil { // the list is only there when nothing runs
		var err error
		if all, err = p.adapters(); err != nil {
			p.problem = err.Error()
		}
	}
	v := p.view(all, time.Now())
	p.mu.Unlock()
	var b bytes.Buffer // complete it first: no half page after an error
	if err := pageTemplate.Execute(&b, v); err != nil {
		http.Error(w, "Cannot build the page: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b.Bytes())
}

type row struct {
	check.Result
	Class, Says string
	Meters      []meter
}

// meter is the latency of one flow next to its latency setting.
type meter struct {
	Name, Text, Class string
	Percent           int
}

type rowGroup struct {
	Name string
	Rows []row
	Fold bool // only the names show, until someone opens it
}

type banner struct {
	Class, Title, Text string
	Now, Max           int // progress; without Max there is no bar
}

type pageView struct {
	examination // with only the last events, newest first: the report has more
	PC, Version string
	Adapters    []dante.Adapter
	Listed      bool // the checked adapter is still one of them
	Busy        bool
	Flows       []string // to and from this PC
	Banner      banner
	Groups      []rowGroup
}

func (p *page) view(all []dante.Adapter, now time.Time) pageView {
	pc, _ := os.Hostname()
	e := p.latest
	v := pageView{examination: e, PC: pc, Version: Version, Adapters: all, Busy: p.stop != nil, Banner: bannerOf(e, p.problem, now)}
	v.Events = slices.Clone(e.Events[max(0, len(e.Events)-20):])
	slices.Reverse(v.Events)
	v.Listed = slices.ContainsFunc(all, func(a dante.Adapter) bool { return a.Name == e.Adapter })
	var todo, fine []row
	for _, r := range e.Results {
		shown := rowOf(r)
		if !e.Listened && r.Live && r.Level == check.Unknown {
			shown.Class, shown.Says, shown.Advice = "wait", "in progress", ""
		}
		for _, f := range r.Flows {
			if name := f.Sender + " to " + f.Receiver; !slices.Contains(v.Flows, name) {
				v.Flows = append(v.Flows, name)
			}
		}
		if r.Level == check.Good && r.Name != "Events" {
			fine = append(fine, shown)
		} else {
			todo = append(todo, shown)
		}
	}
	slices.SortStableFunc(todo, func(a, b row) int { return cmp.Compare(b.Level, a.Level) })
	v.Groups = []rowGroup{{Rows: todo}, {Name: "Stress test", Rows: stressRows(e)}, {Name: "Checks OK", Rows: fine, Fold: true}}
	return v
}

func stressRows(e examination) []row {
	if !e.Listened {
		return nil
	}
	var rows []row
	for i, phase := range e.Planned {
		switch {
		case i < len(e.Tested):
			rows = append(rows, rowOf(e.Tested[i]))
		case i == len(e.Tested) && !e.Done:
			rows = append(rows, row{Result: check.Result{Name: phase.Name, Found: "In progress, " + check.Duration(phase.Length)}, Class: "wait", Says: "in progress"})
		case !e.Done:
			rows = append(rows, row{Result: check.Result{Name: phase.Name, Found: "Queued"}, Class: "later", Says: "queued"})
		}
	}
	return rows
}

var classes = map[check.Level]string{check.Good: "ok", check.Warning: "warning", check.Bad: "critical", check.Unknown: "unknown"}

func rowOf(r check.Result) row {
	shown := row{Result: r, Class: classes[r.Level], Says: r.Level.String()}
	for _, f := range r.Flows {
		if used := f.Used(); used != 0 {
			shown.Meters = append(shown.Meters, meter{
				Name:    f.Sender + " to " + f.Receiver,
				Text:    check.Milliseconds(f.Peak) + " of " + check.Milliseconds(f.Limit),
				Percent: int(min(100, used)), Class: classes[check.Timing(f.NewLate, used, f.Counted)],
			})
		}
	}
	return shown
}

func bannerOf(e examination, problem string, now time.Time) banner {
	switch {
	case problem != "":
		return banner{Class: "critical", Title: "The check failed", Text: check.Sentence(problem) + "."}
	case e.Adapter == "":
		return banner{Title: "Choose the network adapter used for Dante", Text: "Click Run check to start. Nothing on this PC or the Dante network is changed."}
	case !e.Done && e.Watch:
		b := banner{Title: "Watching the Dante network", Text: "Since " + check.Clock(e.Started) + ". Click Stop when you have seen enough."}
		if i := slices.IndexFunc(e.Results, func(r check.Result) bool { return r.Flows != nil }); i >= 0 {
			b.Text += " " + e.Results[i].Found + "."
			if e.Results[i].Level == check.Bad {
				b.Class = "critical"
			}
		}
		return b
	case !e.Done && !e.Listened:
		length, left := e.Until.Sub(e.Started), max(0, e.Until.Sub(now)).Round(time.Second)
		return banner{Title: "Listening to the Dante network", Text: check.Duration(left) + " left. The list updates by itself.",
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
	late, count, names := false, map[check.Level]int{}, map[check.Level][]string{}
	for _, r := range all {
		count[r.Level]++
		if late = late || r.Symptom && r.Level == check.Bad; !r.Symptom {
			names[r.Level] = append(names[r.Level], r.Name)
		}
	}
	causes := slices.Concat(names[check.Bad], names[check.Warning])
	b := banner{Class: "ok", Title: "All checks passed", Text: "No problems found for Dante on this PC."}
	worst := check.Worst(all)
	switch {
	case late && len(causes) > 0:
		b.Class, b.Title, b.Text = "critical", "Latency too high", "Fix first: "+strings.Join(causes, ", ")+". Then test again."
	case late:
		b.Class, b.Title, b.Text = "critical", "Latency too high", "No other check shows a cause. A watch lists the times. Compare them with Event Viewer (eventvwr.msc)."
	case worst == check.Bad:
		b.Class, b.Title, b.Text = "critical", "Problems found", fmt.Sprintf("Start at the top of the list. Problems: %d, warnings: %d.", count[check.Bad], count[check.Warning])
	case worst == check.Warning:
		b.Class, b.Title, b.Text = "warning", "Warnings found", fmt.Sprintf("Start at the top of the list. Warnings: %d.", count[check.Warning])
	case worst == check.Unknown:
		b.Class, b.Title, b.Text = "", "Some checks could not be completed", fmt.Sprintf("Unknown: %d. The rest is OK.", count[check.Unknown])
	}
	if e.Stopped && !e.Watch { // a watch always ends this way
		b.Text = "These are the results so far. " + b.Text
		if worst < check.Warning {
			b.Class, b.Title = "", "Stopped"
		}
	}
	return b
}
