package check

import (
	"cmp"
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

// Phase is one kind of load.
type Phase struct {
	Name   string
	Length time.Duration

	threads  int           // per core
	on, off  time.Duration // without off, a thread never rests
	memory   int           // bytes that every thread copies, instead of calculating
	programs bool          // start programs instead of calculating
	writers  int           // extra threads that write to the disk
	full     bool          // should keep every core busy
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
		{Name: "Memory", Length: short, threads: 1, memory: 32 << 20, full: true},
		{Name: "Disk and bursts", Length: short, threads: 2, on: 300 * ms, off: 700 * ms, writers: 4},
		{Name: "Starting programs", Length: short, threads: 1, programs: true},
		{Name: "All cores for 90 s", Length: 90 * time.Second, threads: 1, full: true},
	}
}

// readEvery is how soon the test stops after a late packet.
const readEvery = 250 * time.Millisecond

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
	if s := l.Network.Snapshot(); s.ListenFailed { // a load without a measurement proves nothing
		return Result{Name: p.Name, Found: s.Missing}, false
	}
	before, errBefore := coreTimes()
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
	after, errAfter := coreTimes()
	busy, busyErr := quietest(before, after), cmp.Or(errBefore, errAfter)
	dante.Sleep(ctx, l.Pause)

	s := l.Network.Snapshot()
	r.Name, r.Symptom = p.Name, true
	r.Level, r.Found, r.Advice = judgeFlows(s)
	if busyErr == nil {
		r.Found += fmt.Sprintf(", lowest core load %d%%", int(busy))
	}
	switch {
	case r.Level > Unknown: // a problem counts, whatever else went wrong
	case ctx.Err() != nil:
		r.Level, r.Advice = Unknown, "Stopped during this phase."
	case r.Level == Good && p.full && (busyErr != nil || busy < 95):
		r.Level, r.Advice = Unknown, "This phase does not count: dantecheck could not confirm a full load on every core."
	}
	if others := newLate(s.Others); others > 0 {
		r.Level = max(r.Level, Warning)
		r.Advice = explain(r.Advice, count(int(others), "new late packet", "new late packets")+" on other flows, with no known link to this PC")
	}
	if loadErr != nil {
		r.Level, r.Advice = max(r.Level, Unknown), explain(r.Advice, "The load failed: "+loadErr.Error())
	}
	r.Advice = explain(r.Advice, s.Missing)
	if stopped = stopped || l.StopLate && newLate(s.Flows) > 0; stopped {
		r.Advice += " The stress test stopped here."
	}
	return r, stopped
}

// quietest returns the load of the quietest core between two readings. A core without a
// measurement counts as quiet.
func quietest(before, after []coreTime) float64 {
	lowest := 100.0
	for i, now := range after[:min(len(before), len(after))] {
		was, busy := before[i], 0.0
		if total := now.total() - was.total(); total > 0 {
			busy = 100 - 100*float64(now.idle-was.idle)/float64(total)
		}
		lowest = min(lowest, busy)
	}
	return lowest
}

// coreTime is the time of a core since startup, as Windows returns it in
// SYSTEM_PROCESSOR_PERFORMANCE_INFORMATION. The kernel time includes the idle time.
type coreTime struct {
	idle, kernel, user int64
	_                  [24]byte
}

func (c coreTime) total() int64 { return c.kernel + c.user }

// burden loads the PC until ctx stops. Every thread is tied to a core. Otherwise Windows puts
// background work on the efficiency cores only, and the test is too light.
func (l Load) burden(ctx context.Context, p Phase) error {
	cores := runtime.NumCPU()
	count := cores*p.threads + p.writers
	// Without this, Go never runs more threads at once than there are cores.
	old := runtime.GOMAXPROCS(cores + count)
	defer runtime.GOMAXPROCS(old)
	defer debug.FreeOSMemory() // otherwise Go keeps the memory of a phase for minutes
	// A garbage collection pauses the program. Under this load that can take seconds, and then
	// dantecheck reads the status messages too late. Near 4 GB it still collects, in case a flood of
	// broken messages fills the memory.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(4 << 30))
	var wg sync.WaitGroup
	var once sync.Once
	var failed error
	begin := time.Now()
	for nr := range count {
		wg.Go(func() {
			runtime.LockOSThread() // without Unlock, the tied thread ends with the goroutine
			pin(nr % cores)
			if err := l.work(ctx, p, nr, begin); err != nil && ctx.Err() == nil {
				once.Do(func() { failed = err })
			}
		})
	}
	wg.Wait()
	return failed
}

func (l Load) work(ctx context.Context, p Phase, nr int, begin time.Time) (err error) {
	var from, to, block []byte
	switch {
	case nr < p.writers:
		block = make([]byte, 4<<20)
		_, _ = rand.Read(block) // never fails
	case p.memory > 0:
		from, to = make([]byte, p.memory), make([]byte, p.memory)
	}
	x := 1.0
	for err == nil && ctx.Err() == nil {
		since := time.Since(begin)
		switch {
		case block != nil: // the disk gets no rest: the bursts are for the processor
			err = writeAndRead(ctx, filepath.Join(l.Dir, fmt.Sprintf("dantecheck-%d.tmp", nr)), block)
		case p.off > 0 && since%(p.on+p.off) >= p.on:
			dante.Sleep(ctx, p.on+p.off-since%(p.on+p.off))
		case from != nil:
			copy(to, from)
		case p.programs:
			err = runProgram(ctx)
		default:
			x = calculate(x)
		}
	}
	runtime.KeepAlive(x)
	return err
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
	_, err = io.Copy(io.Discard, io.NewSectionReader(f, 0, math.MaxInt64))
	return err
}
