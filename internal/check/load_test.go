package check

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// fakeNetwork gives these snapshots, and the last one again and again. Restart skips one, and a
// phase starts with one.
type fakeNetwork []dante.Snapshot

func (n *fakeNetwork) Restart() { n.Snapshot() }

func (n *fakeNetwork) Snapshot() dante.Snapshot {
	s := (*n)[0]
	if len(*n) > 1 {
		*n = (*n)[1:]
	}
	return s
}

func audio(peak time.Duration, late uint32) dante.Snapshot {
	return dante.Snapshot{Flows: []dante.Flow{measured(peak, 0, late)}}
}

func TestLoadRunsEveryPhase(t *testing.T) {
	before := runtime.GOMAXPROCS(0)
	dir := t.TempDir()
	phases, done := Phases(), 0
	for i := range phases {
		phases[i].Length = 300 * time.Millisecond
	}
	Load{Dir: dir, Network: &fakeNetwork{audio(0, 9), audio(time.Millisecond, 0)}}.Run(t.Context(), phases, func(r Result) {
		busy := 0 // this test may have to share the processor, and only Windows tells how busy it was
		_, core, _ := strings.Cut(r.Found, "lowest core load ")
		_, _ = fmt.Sscanf(core, "%d%%", &busy)
		if (r.Level == Good) != (!phases[done].full || busy >= 95) {
			t.Errorf("%+v", r)
		}
		done++
	})
	if done != len(phases) {
		t.Errorf("only %d phases ran", done)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
		t.Errorf("files were left behind: %v %v", left, err)
	}
	if now := runtime.GOMAXPROCS(0); now != before {
		t.Errorf("GOMAXPROCS stayed at %d, was %d", now, before)
	}
}

func TestLoadRunsWithoutGarbageCollection(t *testing.T) {
	settings := func() [2]uint64 {
		s := []metrics.Sample{{Name: "/gc/gogc:percent"}, {Name: "/gc/gomemlimit:bytes"}}
		metrics.Read(s)
		return [2]uint64{s[0].Value.Uint64(), s[1].Value.Uint64()}
	}
	before, off := settings(), [2]uint64{math.MaxUint64, 4 << 30}
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	done := make(chan error)
	go func() { done <- Load{}.burden(ctx, Phase{threads: 1}) }()
	for settings() != off && dante.Sleep(ctx, time.Millisecond) {
	}
	if ctx.Err() != nil {
		t.Errorf("garbage collection at %d during the load, want %d", settings(), off)
	}
	stop()
	if err := <-done; err != nil || settings() != before {
		t.Errorf("after the load: %v, garbage collection at %d, was %d", err, settings(), before)
	}
}

func TestLoadJudges(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	halfway, stop := context.WithTimeout(t.Context(), 100*ms)
	defer stop()
	short, long := Phase{Length: ms}, Phase{Length: time.Hour}
	onDisk := Phase{Length: 300 * ms, writers: 4} // in a folder that does not exist
	good, late := fakeNetwork{audio(ms, 0)}, fakeNetwork{audio(ms, 1)}
	gone := audio(ms, 3) // listening fails after the late packet
	gone.ListenFailed, gone.Missing, gone.Flows[0].Counted = true, "Gone", false
	partly, tight := audio(ms, 0), audio(5*ms, 0)
	partly.Missing, tight.Missing = "Gone", "Gone"
	others := dante.Snapshot{Missing: "Gone", Others: gone.Flows}
	alsoOthers := func(s dante.Snapshot) fakeNetwork { s.Others = gone.Flows; return fakeNetwork{s} }
	for _, c := range []struct {
		name    string
		ctx     context.Context
		phase   Phase
		network fakeNetwork
		stop    bool
		phases  int // of the two
		want    Level
		text    string
	}{
		{"cancelled halfway", halfway, long, good, false, 1, Unknown, "Stopped during this phase"},
		{"little headroom", t.Context(), short, fakeNetwork{tight}, true, 2, Warning, "Peak latency up to 50% of the latency setting (5.0 ms), 0 new late"},
		{"late on other flows", t.Context(), short, fakeNetwork{others}, true, 2, Warning, "3 new late packets on other flows, with no known link to this PC. Gone."},
		{"late on other flows only", t.Context(), short, alsoOthers(good[0]), true, 2, Warning, "3 new late packets on other flows, with no known link to this PC."},
		{"late here and on other flows", t.Context(), short, alsoOthers(late[0]), false, 2, Bad, "Audio may drop out. 3 new late packets on other flows"},
		{"load fails", t.Context(), onDisk, good, true, 2, Unknown, "The load failed: open "},
		{"load fails, but late", t.Context(), onDisk, late, false, 2, Bad, "Audio may drop out. The load failed"},
		{"no load on a core, but late", t.Context(), Phase{full: true}, late, false, 2, Bad, "Audio may drop out"},
		{"no load on a core", t.Context(), Phase{full: true}, good, true, 2, Unknown, "does not count"},
		{"not complete", t.Context(), short, fakeNetwork{partly}, true, 2, Unknown, "Gone."},
		{"cannot listen, so no load", t.Context(), long, fakeNetwork{gone}, true, 2, Unknown, "Gone"},
		{"cancelled", cancelled, long, good, false, 1, Unknown, "Stopped during this phase"},
		{"cancelled, but little headroom", cancelled, long, fakeNetwork{tight}, false, 1, Warning, "Keep the peak latency below 50%"},
		{"cancelled, but late", cancelled, long, late, false, 1, Bad, "Audio may drop out"},
		{"late", t.Context(), long, fakeNetwork{good[0], good[0], gone}, true, 1, Bad, "Audio may drop out. Gone. The stress test stopped here."},
		{"late, still listening", t.Context(), long, late, true, 1, Bad, "Audio may drop out. The stress test stopped here."},
		{"late, go on", t.Context(), short, fakeNetwork{good[0], good[0], gone}, false, 2, Bad, "Audio may drop out. Gone."},
		{"late, then another sender", t.Context(), long, fakeNetwork{good[0], good[0], gone, others}, true, 1, Warning, "The stress test stopped here."},
		{"late, but no packet reported", t.Context(), short, fakeNetwork{audio(10*ms, 0)}, true, 2, Bad, "Audio may drop out."},
	} {
		var results []Result
		l := Load{Dir: filepath.Join(t.TempDir(), "missing"), StopLate: c.stop, Network: &c.network}
		l.Run(c.ctx, []Phase{c.phase, short}, func(r Result) { results = append(results, r) })
		stopped := strings.Contains(results[0].Advice, "The stress test stopped here.")
		if stopped != (c.stop && c.phases == 1) || len(results) != c.phases || results[0].Level != c.want || !strings.Contains(results[0].Found+" "+results[0].Advice, c.text) {
			t.Errorf("%s: %+v", c.name, results)
		}
	}
}

func TestQuietest(t *testing.T) {
	t.Parallel()
	before := []coreTime{{idle: 5, kernel: 10}, {}}
	for want, after := range map[float64][]coreTime{
		94: {{idle: 5, kernel: 60, user: 50}, {idle: 6, kernel: 6, user: 94}},
		0:  {{idle: 5, kernel: 60, user: 50}, {}}, // Windows has not updated the second core yet
	} {
		if got := quietest(before, after); got != want {
			t.Errorf("%v, want %v", got, want)
		}
	}
}
