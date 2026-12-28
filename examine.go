package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

type options struct {
	adapter  dante.Adapter
	groups   dante.Groups
	duration time.Duration
	phases   []check.Phase // empty means no stress test
	pause    time.Duration
	stopLate bool   // end the stress test at the first late packet
	watch    bool   // listen for a long time and save a report
	reports  string // folder for the reports
}

const (
	refreshEvery = 500 * time.Millisecond // more often than devices send their latency
	saveEvery    = time.Minute
)

// examination is the state of a check, also while it runs.
type examination struct {
	Adapter  string // empty: not started yet
	Started  time.Time
	Until    time.Time // when listening ends
	Listened bool      // listening is over
	Results  []check.Result
	Planned  []check.Phase
	Tested   []check.Result // one per phase of the stress test
	Done     bool
	Stopped  bool // by the user

	Watch   bool
	Events  []check.Event // oldest first
	Flows   []dante.Flow
	Report  string // file with the report
	Unsaved string // why the report is not saved
}

func (e examination) all() []check.Result { return slices.Concat(e.Results, e.Tested) }

// examine checks the PC from the state that begin returned, and passes every new state to show.
// If ctx stops, the state of that moment remains.
func examine(ctx context.Context, o options, e examination, show func(examination)) error {
	network, err := dante.NewNetwork(o.adapter, o.groups)
	if err != nil {
		return err
	}
	listening, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { stop(); wg.Wait() }()
	wg.Go(func() { network.Run(listening) })

	facts := check.Collect(o.adapter)
	log := check.NewWatch(time.Now()) // after reading the PC, because that can take a while
	timeUp, cancel := context.WithDeadline(ctx, e.Until)
	defer cancel()
	refresh := time.NewTicker(refreshEvery)
	defer refresh.Stop()
	var saved time.Time
	for !e.Listened {
		select {
		case <-timeUp.Done():
			e.Listened = true
		case <-refresh.C:
		}
		now := time.Now()
		s, problem := network.Snapshot()
		news := log.Add(now, s, problem)
		due := e.Listened || o.watch && (news || now.Sub(saved) >= saveEvery)
		if due {
			facts.Recount(o.adapter.Interface)
		}
		facts.Network = check.From(s, problem)
		e.Results, e.Events, e.Flows = check.Judge(facts), log.Events(), log.Flows()
		if o.watch || len(e.Events) > 0 { // the verdict counts what happened, also if it is over
			e.Results = slices.Insert(e.Results, 0, log.Result())
		}
		if o.watch && due {
			saved, e.Unsaved = now, ""
			if err := save(e); err != nil {
				e.Unsaved = err.Error()
			}
		}
		show(e)
	}
	if len(o.phases) > 0 && ctx.Err() == nil {
		err = stress(ctx, network, o, &e, show)
	}
	e.Stopped, e.Done = ctx.Err() != nil, true
	show(e)
	return err
}

// begin returns the state of a check that just starts.
func begin(o options) examination {
	now := time.Now()
	e := examination{Adapter: o.adapter.Name, Started: now, Until: now.Add(o.duration), Planned: o.phases, Watch: o.watch}
	if o.watch {
		e.Report = filepath.Join(o.reports, "watch-"+now.Format("20060102-150405")+".txt")
	}
	return e
}

// save writes the report. The old one stays until the new one is complete.
func save(e examination) error {
	// Everyone can write in ProgramData, and dantecheck often runs as administrator. A Root does
	// not follow links to a folder or file somewhere else.
	dir := filepath.Dir(e.Report)
	root, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll(filepath.Base(dir), 0o755); err != nil {
		return err
	}
	name := filepath.Join(filepath.Base(dir), filepath.Base(e.Report))
	var b bytes.Buffer
	pc, _ := os.Hostname()
	fmt.Fprintf(&b, "dantecheck %s on %s, adapter %s\nStarted %s, last update %s\n\n", Version, pc, e.Adapter, check.Clock(e.Started), check.Clock(time.Now()))
	check.Write(&b, e.Results)
	check.WriteWatch(&b, e.Events, e.Flows)
	_ = root.Remove(name + ".new") // from an earlier attempt
	f, err := root.OpenFile(name+".new", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b.Bytes())
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(name+".new", name)
}

func stress(ctx context.Context, network *dante.Network, o options, e *examination, show func(examination)) (err error) {
	if s, err := network.Snapshot(); err != nil {
		return fmt.Errorf("cannot run the stress test: %w", err)
	} else if !s.Up {
		return errors.New("cannot run the stress test: no recent Dante status messages heard from this PC")
	} else if len(s.Flows) == 0 {
		return errors.New("cannot run the stress test: this PC has no audio flows to measure")
	}
	dir, err := os.MkdirTemp("", "dantecheck-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	l := check.Load{Dir: dir, Pause: o.pause, StopLate: o.stopLate, Read: network.Snapshot, Done: func(p check.PhaseResult) {
		e.Tested = append(e.Tested, p.Result())
		show(*e)
	}}
	l.Run(ctx, o.phases)
	return nil
}
