package main

import (
	"bytes"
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

var pageTemplate = template.Must(template.ParseFS(assets, "page.html"))

// page shows the check. It can only be opened on this PC.
type page struct {
	ctx      context.Context
	options  options
	adapters func() ([]dante.Adapter, error)
	host     string // what the browser calls us

	mu      sync.Mutex
	stop    context.CancelFunc // nil if nothing runs
	done    chan struct{}      // closed when the check is done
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
	p := &page{ctx: ctx, options: o, adapters: adapters, host: l.Addr().String()}
	defer p.halt()
	if err := p.start(adapter, task{}); !errors.Is(err, errNoAdapter) { // with another name, the user chooses from the list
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
		do := task{watch: asked("watch"), stress: asked("stress"), stopLate: asked("stop-late")}
		if do.stress && !asked("off-air") {
			http.Error(w, "First confirm that this PC is off air and not recording.", http.StatusBadRequest)
			return
		}
		p.fail(p.start(r.PostFormValue("adapter"), do))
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

// task is what happens after a click. Everything starts with the normal check.
type task struct {
	watch    bool
	stress   bool
	stopLate bool // end the stress test at the first late packet
}

// watchTime is a limit in case someone forgets it. Usually the user stops earlier.
const watchTime = 7 * 24 * time.Hour

// start begins a check, unless one is running.
func (p *page) start(name string, do task) error {
	all, err := p.adapters()
	if err != nil {
		return err
	}
	o := p.options
	o.phases = nil
	if o.adapter, err = pick(all, name); err != nil {
		return err
	}
	switch {
	case do.stress:
		o.phases, o.stopLate = p.options.phases, do.stopLate
		o.duration = min(o.duration, listenTime) // the off-air checkbox is about right now
	case do.watch:
		o.watch, o.duration = true, watchTime
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		return nil
	}
	ctx, stop := context.WithCancel(p.ctx)
	p.stop, p.problem = stop, ""
	e := begin(o)
	p.latest = e
	done := make(chan struct{})
	p.done = done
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
	stop, done := p.stop, p.done
	p.mu.Unlock()
	if stop != nil {
		stop()
		<-done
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
	Events      []check.Event // newest first
	Note        string
}

// meter is the latency of one flow next to its latency setting.
type meter struct {
	Name, Text, Class string
	Percent           int
}

type rowGroup struct {
	Name string
	Rows []row
}

type banner struct {
	Class, Title, Text string
	Now, Max           int // progress; without Max there is no bar
}

type pageView struct {
	PC, Version, Adapter string
	Adapters             []dante.Adapter
	Busy, More           bool
	Refresh              int      // in milliseconds
	Flows                []string // to and from this PC
	Banner               banner
	Groups               []rowGroup
}

func (p *page) view(all []dante.Adapter, now time.Time) pageView {
	pc, _ := os.Hostname()
	e := p.latest
	v := pageView{PC: pc, Version: Version, Adapter: e.Adapter, Adapters: all, Busy: p.stop != nil}
	v.More = !v.Busy && e.Done
	v.Banner = bannerOf(e, p.problem, now)
	if v.Refresh = 500; e.Watch {
		v.Refresh = 2000 // this can take a night
	}
	for i, r := range e.Results {
		if len(v.Groups) == 0 || v.Groups[len(v.Groups)-1].Name != r.Group {
			v.Groups = append(v.Groups, rowGroup{Name: r.Group})
		}
		g := &v.Groups[len(v.Groups)-1]
		shown := rowOf(r)
		if !e.Listened && r.Live && r.Level == check.Unknown {
			shown.Class, shown.Says, shown.Advice = "wait", "in progress", ""
		}
		if i == 0 {
			shown.Events = newest(e.Events)
		}
		if e.Watch && i == 0 {
			shown.Note = "Report: " + e.Report
			if e.Unsaved != "" {
				shown.Note = "The report could not be saved: " + e.Unsaved
			}
		}
		for _, f := range r.Flows {
			if name := f.Sender + " to " + f.Receiver; !slices.Contains(v.Flows, name) {
				v.Flows = append(v.Flows, name)
			}
		}
		g.Rows = append(g.Rows, shown)
	}
	if len(e.Planned) > 0 && e.Listened {
		v.Groups = append(v.Groups, rowGroup{Name: "Stress test", Rows: stressRows(e)})
	}
	return v
}

func stressRows(e examination) []row {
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

// newest returns the last events, newest first. The report has more of them.
func newest(events []check.Event) []check.Event {
	last := slices.Clone(events[max(0, len(events)-20):])
	slices.Reverse(last)
	return last
}

var classes = map[check.Level]string{check.Good: "ok", check.Warning: "warning", check.Bad: "critical", check.Unknown: "unknown"}

func rowOf(r check.Result) row {
	return row{Result: r, Class: classes[r.Level], Says: r.Level.String(), Meters: metersOf(r.Flows)}
}

func metersOf(flows []dante.Flow) []meter {
	var all []meter
	for _, f := range flows {
		if f.Limit <= 0 || f.Peak <= 0 {
			continue
		}
		share := 100 * float64(f.Peak) / float64(f.Limit)
		level := check.Timing(f.NewLate, share)
		if level == check.Good && !f.Counted {
			level = check.Unknown
		}
		all = append(all, meter{
			Name:    f.Sender + " to " + f.Receiver,
			Text:    check.Milliseconds(f.Peak) + " of " + check.Milliseconds(f.Limit),
			Percent: int(min(100, share)), Class: classes[level],
		})
	}
	return all
}

func bannerOf(e examination, problem string, now time.Time) banner {
	switch {
	case problem != "":
		return banner{Class: "critical", Title: "The check failed", Text: check.Sentence(problem) + "."}
	case e.Adapter == "":
		return banner{Title: "Choose the network adapter used for Dante", Text: "Click Run check to start. Nothing on this PC or the Dante network is changed."}
	case !e.Done && e.Watch:
		b := banner{Title: "Watching the Dante network", Text: "No late packets reported on flows to or from this PC so far."}
		switch {
		case len(e.Results) > 0 && e.Results[0].Level == check.Bad:
			b.Class, b.Text = "critical", "Late packets were reported on flows to or from this PC."
		case !slices.ContainsFunc(e.Results, func(r check.Result) bool { return len(r.Flows) > 0 }):
			b.Text = "No audio flows to or from this PC heard yet."
		}
		b.Text = "Since " + check.Clock(e.Started) + ". " + b.Text + " Click Stop when you have seen enough."
		return b
	case !e.Done && !e.Listened:
		length, left := e.Until.Sub(e.Started), max(0, e.Until.Sub(now)).Round(time.Second)
		return banner{Title: "Listening to the Dante network", Text: check.Duration(left) + " left. The list updates by itself.",
			Now: int((length - left) / time.Second), Max: int(length / time.Second)}
	case !e.Done:
		return banner{Title: "Stress test running", Text: fmt.Sprintf("Phase %d of %d. Click Stop to end the test.", min(len(e.Tested)+1, len(e.Planned)), len(e.Planned)),
			Now: len(e.Tested), Max: len(e.Planned)}
	}
	all := e.all()
	names := map[check.Level][]string{}
	for _, r := range all {
		names[r.Level] = append(names[r.Level], r.Name)
	}
	b := banner{Class: "ok", Title: "All checks passed", Text: "No problems found for Dante on this PC."}
	worst := check.Worst(all)
	if (e.Watch || len(e.Events) > 0) && len(names[worst]) > 1 { // rather name the cause than the list of events
		names[worst] = slices.DeleteFunc(names[worst], func(name string) bool { return name == e.Results[0].Name })
	}
	switch worst {
	case check.Bad:
		b.Class, b.Title, b.Text = "critical", "Problems found", "Fix first: "+list(names[check.Bad])+"."
	case check.Warning:
		b.Class, b.Title, b.Text = "warning", "Warnings found", "Check: "+list(names[check.Warning])+"."
	case check.Unknown:
		b.Class, b.Title, b.Text = "", "Some checks could not be completed", "Unknown: "+list(names[check.Unknown])+"."
	}
	if e.Stopped && !e.Watch { // a watch always ends this way
		b.Class, b.Title, b.Text = "", "Stopped", "These are the results so far. "+b.Text
	}
	return b
}

func list(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
