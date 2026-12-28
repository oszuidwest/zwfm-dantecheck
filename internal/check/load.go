package check

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

type kind int

const (
	compute kind = iota
	ramp
	memory
	disk
	programs
)

// Phase is one kind of load.
type Phase struct {
	Name   string
	Length time.Duration

	kind    kind
	threads int           // per core
	on, off time.Duration // without off, a thread never rests
	high    bool          // high priority
	full    bool          // should keep every core busy
}

// Phases returns all phases of the stress test.
func Phases() []Phase {
	const short = 20 * time.Second
	ms := time.Millisecond
	return []Phase{
		{Name: "Idle", Length: short},
		{Name: "All cores", Length: short, threads: 1, full: true},
		{Name: "Overload", Length: short, threads: 4, full: true},
		{Name: "Bursts", Length: short, threads: 2, on: 300 * ms, off: 700 * ms},
		{Name: "Rapid switching", Length: short, threads: 2, on: 20 * ms, off: 20 * ms},
		{Name: "Ramp", Length: short, kind: ramp, threads: 1},
		{Name: "High priority", Length: short, threads: 1, on: 500 * ms, off: 500 * ms, high: true},
		{Name: "Memory", Length: short, kind: memory, threads: 1, full: true},
		{Name: "Disk and bursts", Length: short, kind: disk, threads: 2, on: 300 * ms, off: 700 * ms},
		{Name: "Starting programs", Length: short, kind: programs, threads: 1},
		{Name: "All cores, 90 s", Length: 90 * time.Second, threads: 1, full: true},
	}
}

// readEvery is more often than devices send their latency, so none is missed.
const readEvery = 250 * time.Millisecond

// diskThreads is how many threads write to the disk. The others calculate.
const diskThreads = 4

// PhaseResult is the outcome of one phase.
type PhaseResult struct {
	Phase         Phase
	Busy          Fact[float64] // load of the quietest core, in percent
	Peak          time.Duration // highest latency during the phase
	Share         Fact[float64] // of the latency setting, in percent
	Late          uint32        // new late packets to and from this PC
	Others        uint32        // new late packets on other flows
	MissingCounts bool          // not every own flow could be compared
	MissingPeak   bool          // not every own flow was measured in this phase
	Stopped       bool          // the test ended here because of late packets
	Err           error
	LoadErr       error
}

// Result turns the outcome into a row of the report.
func (p PhaseResult) Result() Result {
	r := Result{Name: p.Phase.Name}
	if p.Err != nil && p.Others == 0 && Timing(p.Late, p.Share.Value) < Warning { // what was measured still counts
		r.Found = Sentence(p.Err.Error())
		return r
	}
	busy := "processor load unknown"
	if p.Busy.Known {
		busy = fmt.Sprintf("quietest core %d%%", int(p.Busy.Value))
	}
	r.Found = Sentence(timingText(p.Peak, p.Share, p.Late, p.MissingCounts || p.Err != nil)) + ", " + busy
	switch timing := Timing(p.Late, p.Share.Value); {
	case timing == Bad:
		r.Level, r.Advice = Bad, "Late packets were reported or latency reached the limit. Check the driver first."
		if p.Stopped {
			r.Advice += " The test stopped here."
		}
	case p.Others > 0:
		r.Level, r.Advice = Warning, "At the same time, receivers reported "+count(int(p.Others), "new late packet", "new late packets")+" on flows not known to be from or to this PC."
	case timing == Warning:
		r.Level, r.Advice = Warning, "At most half of the latency setting is left as headroom."
	case p.LoadErr != nil:
		r.Found = Sentence(p.LoadErr.Error())
	case !p.Share.Known:
		r.Advice = p.Share.Why
	case p.MissingPeak:
		r.Advice = "Not every flow had a latency measurement in this phase."
	case p.Phase.full && (!p.Busy.Known || p.Busy.Value < 95):
		r.Advice = "Could not confirm a full load on every core, so this phase proves nothing."
	case !p.MissingCounts:
		r.Level = Good
	}
	return r
}

// Load is the stress test.
type Load struct {
	Dir      string        // for temporary files
	Pause    time.Duration // after each phase: the counters arrive about every second
	StopLate bool          // stop at the first late packet
	Read     func() (dante.Snapshot, error)
	Done     func(PhaseResult)
}

// Run goes through the phases and passes each outcome to Done.
func (l Load) Run(ctx context.Context, phases []Phase) {
	for _, p := range phases {
		r := l.phase(ctx, p)
		if ctx.Err() != nil {
			r.Err = errors.New("cancelled")
		}
		r.Stopped = l.StopLate && r.Late > 0
		l.Done(r)
		if r.Stopped || ctx.Err() != nil {
			return
		}
	}
}

var errSilent = errors.New("no recent Dante status messages heard from this PC")

func (l Load) phase(ctx context.Context, p Phase) PhaseResult {
	r := PhaseResult{Phase: p}
	before, err := l.Read()
	if err != nil {
		r.Err = err
		return r
	}
	times, busyErr := coreTimes()
	begin := time.Now()

	end := begin.Add(p.Length)
	loadCtx, stop := context.WithDeadline(ctx, end)
	defer stop()
	loaded := make(chan error, 1)
	go func() { loaded <- l.burden(loadCtx, p) }()

	known := slices.Concat(before.Flows, before.Others) // a flow can turn out to be from this PC
	// Peak in a snapshot covers all time since the start. This phase needs its own.
	measured := map[string]bool{}
	var during []dante.Flow
	var seen uint32
	for loadCtx.Err() == nil {
		sleep(loadCtx, readEvery) // also read at the end of the phase
		s, err := l.Read()
		if err != nil {
			r.Err = err // late packets can be missed now
			continue
		}
		if !s.Up {
			r.Err = errSilent
		}
		r.MissingCounts = r.MissingCounts || slices.ContainsFunc(s.Flows, func(f dante.Flow) bool { return !f.Counted })
		late, _ := newLate(known, s.Flows)
		seen = max(seen, late) // a flow can be gone at the next reading
		if l.StopLate && seen > 0 {
			stop() // that is proof enough
		}
		for _, f := range s.Flows {
			if f.LatencyAt.Before(begin) || f.LatencyAt.After(end) {
				continue // measured outside this phase
			}
			f.Peak, measured[f.Key] = f.Latency, true
			during = append(during, f)
		}
	}
	r.Busy = From(quietest(times, busyErr))
	r.Peak, r.Share = highest(during)
	r.LoadErr = <-loaded
	r.Late = seen // also if the next reading fails
	if !sleep(ctx, l.Pause) {
		return r
	}
	after, err := l.Read()
	if err != nil {
		r.Err = err
		return r
	}
	late, matched := newLate(known, after.Flows)
	r.Late = max(seen, late)
	switch {
	case !after.Up || !after.Heard.After(before.Heard):
		r.Err = errSilent
	case len(after.Flows) == 0:
		r.Err = errors.New("no flows to measure")
	default:
		r.MissingCounts = r.MissingCounts || !before.Complete || !after.Complete || matched != len(before.Flows) || matched != len(after.Flows)
		r.MissingPeak = slices.ContainsFunc(after.Flows, func(f dante.Flow) bool { return !measured[f.Key] })
		r.Others, _ = newLate(known, after.Others)
	}
	return r
}

// newLate adds up the new late packets, and counts the flows with a recent counter both times.
func newLate(before, after []dante.Flow) (late uint32, matched int) {
	previous := make(map[string]dante.Flow, len(before))
	for _, f := range before {
		previous[f.Key] = f
	}
	for _, f := range after {
		old := previous[f.Key] // a new flow started at zero
		late += f.NewLate - old.NewLate
		if old.Counted && f.Counted {
			matched++
		}
	}
	return late, matched
}

// quietest returns the load of the quietest core since the previous reading.
func quietest(before []coreTime, err error) (float64, error) {
	if err != nil {
		return 0, err
	}
	after, err := coreTimes()
	if err != nil {
		return 0, err
	}
	lowest := 100.0
	for i := range min(len(before), len(after)) {
		if total := after[i].total - before[i].total; total > 0 {
			lowest = min(lowest, 100-100*float64(after[i].idle-before[i].idle)/float64(total))
		}
	}
	return lowest, nil
}

// coreTime is the time of a core since startup.
type coreTime struct{ idle, total int64 }

// burden loads the PC until ctx stops. Every thread is tied to a core. Otherwise Windows puts
// background work on the efficiency cores only, and the test is too light.
func (l Load) burden(ctx context.Context, p Phase) error {
	cores := runtime.NumCPU()
	count := cores * p.threads
	if p.kind == disk {
		count += diskThreads
	}
	// Without this, Go never runs more threads at once than there are cores.
	old := runtime.GOMAXPROCS(cores + count)
	defer runtime.GOMAXPROCS(old)
	if p.high {
		if err := raisePriority(true); err != nil {
			return fmt.Errorf("high priority: %w", err)
		}
		defer func() { _ = raisePriority(false) }()
	}
	defer debug.FreeOSMemory() // otherwise Go keeps the memory of a phase for minutes
	var wg sync.WaitGroup
	var once sync.Once
	var failed error
	begin := time.Now()
	for nr := range count {
		wg.Go(func() {
			runtime.LockOSThread() // without Unlock, the tied thread ends with the goroutine
			pin(nr % cores)
			if err := l.work(ctx, p, nr, cores, begin); err != nil && ctx.Err() == nil {
				once.Do(func() { failed = err })
			}
		})
	}
	wg.Wait()
	return failed
}

func (l Load) work(ctx context.Context, p Phase, nr, cores int, begin time.Time) error {
	var from, to, block []byte
	switch {
	case p.kind == memory:
		from, to = make([]byte, 32<<20), make([]byte, 32<<20)
	case p.kind == disk && nr < diskThreads:
		block = make([]byte, 4<<20)
		_, _ = rand.Read(block) // never fails
	}
	x := 1.0
	for ctx.Err() == nil {
		since := time.Since(begin)
		switch {
		case p.kind == ramp && float64(nr) >= rampLevel(since, p.Length)*float64(cores):
			sleep(ctx, 5*time.Millisecond)
		case block != nil: // the disk gets no rest: the bursts are for the processor
			if err := writeAndRead(ctx, filepath.Join(l.Dir, fmt.Sprintf("dantecheck-%d.tmp", nr)), block); err != nil {
				return err
			}
		case p.off > 0 && since%(p.on+p.off) >= p.on:
			sleep(ctx, p.on+p.off-since%(p.on+p.off))
		case p.kind == memory:
			copy(to, from)
		case p.kind == programs:
			if err := runProgram(ctx); err != nil {
				return err
			}
		default:
			x = calculate(x)
		}
	}
	runtime.KeepAlive(x)
	return nil
}

// rampLevel goes from nothing to everything and back in eight steps.
func rampLevel(since, length time.Duration) float64 {
	levels := [...]float64{0, 0.25, 0.5, 0.75, 1, 0.75, 0.5, 0.25}
	return levels[min(int(since*time.Duration(len(levels))/length), len(levels)-1)]
}

func calculate(x float64) float64 {
	for i := range 20000 {
		x = math.Sqrt(x*float64(i)+1.5) + x*0.5
	}
	return x
}

func writeAndRead(ctx context.Context, name string, block []byte) (err error) {
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) // never through a link
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close(), os.Remove(name)) }()
	for i := 0; i < 16 && ctx.Err() == nil; i++ {
		if _, err := f.Write(block); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, f)
	return err
}

// sleep waits, and reports whether the time passed before ctx stopped.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
