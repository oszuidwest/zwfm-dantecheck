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

// readEvery is how soon the test stops after a late packet.
const readEvery = 250 * time.Millisecond

// diskThreads is how many threads write to the disk. The others calculate.
const diskThreads = 4

// Load is the stress test.
type Load struct {
	Network interface { // the measurement
		Restart()
		Snapshot() dante.Snapshot
	}
	Dir      string        // for temporary files
	Pause    time.Duration // after a phase: the counters arrive about every second
	StopLate bool          // stop at the first late packet
}

// Run goes through the phases and passes each result to done.
func (l Load) Run(ctx context.Context, phases []Phase, done func(Result)) {
	for _, p := range phases {
		r, stopped := l.phase(ctx, p)
		done(r)
		if stopped || ctx.Err() != nil {
			return
		}
	}
}

// phase puts one kind of load on this PC, and judges how the audio arrived during that time. It
// reports whether a late packet stops the test.
func (l Load) phase(ctx context.Context, p Phase) (r Result, stopped bool) {
	l.Network.Restart()
	times, busyErr := coreTimes()
	loading, stop := context.WithTimeout(ctx, p.Length)
	defer stop()
	loaded := make(chan error, 1)
	go func() { loaded <- l.burden(loading, p) }()
	for l.StopLate && dante.Sleep(loading, readEvery) {
		if stopped = newLate(l.Network.Snapshot().Flows) > 0; stopped {
			stop() // that is proof enough
		}
	}
	<-loading.Done()
	loadErr := <-loaded
	busy, busyErr := quietest(times, busyErr)
	dante.Sleep(ctx, l.Pause)

	s := l.Network.Snapshot()
	r.Name = p.Name
	r.Level, r.Found, r.Advice = judgeFlows(s)
	if busyErr == nil {
		r.Found += fmt.Sprintf(", quietest core %d%%", int(busy))
	}
	switch others := newLate(s.Others); {
	case r.Level == Bad:
	case others > 0:
		r.Level, r.Advice = Warning, "At the same time, receivers reported "+count(int(others), "new late packet", "new late packets")+" on flows not known to be from or to this PC."
	case r.Level == Warning:
	case ctx.Err() != nil:
		r.Level, r.Advice = Unknown, "Cancelled."
	case loadErr != nil:
		r.Level, r.Advice = Unknown, "The load failed: "+loadErr.Error()
	case r.Level == Good && p.full && (busyErr != nil || busy < 95):
		r.Level, r.Advice = Unknown, "Could not confirm a full load on every core, so this phase proves nothing."
	}
	r.Advice = explain(r.Advice, s.Missing)
	if stopped = stopped || l.StopLate && newLate(s.Flows) > 0; stopped {
		r.Advice += " The test stopped here."
	}
	return r, stopped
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
			dante.Sleep(ctx, 5*time.Millisecond)
		case block != nil: // the disk gets no rest: the bursts are for the processor
			if err := writeAndRead(ctx, filepath.Join(l.Dir, fmt.Sprintf("dantecheck-%d.tmp", nr)), block); err != nil {
				return err
			}
		case p.off > 0 && since%(p.on+p.off) >= p.on:
			dante.Sleep(ctx, p.on+p.off-since%(p.on+p.off))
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
