package check

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// fakeNetwork gives these snapshots, and the last one again and again. Restart skips one.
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

func TestRampLevel(t *testing.T) {
	for at, want := range map[time.Duration]float64{0: 0, 9: 1, 15: 0.25, 40: 0.25} {
		if got := rampLevel(at, 16); got != want {
			t.Errorf("at %d: %v, want %v", at, got, want)
		}
	}
}

func TestLoadRunsEveryPhase(t *testing.T) {
	before := runtime.GOMAXPROCS(0)
	dir := t.TempDir()
	for _, p := range Phases() {
		p.Length = 300 * time.Millisecond
		r, _ := Load{Dir: dir, Network: &fakeNetwork{audio(0, 9), audio(time.Millisecond, 0)}}.phase(t.Context(), p)
		busy := 0 // this test may have to share the processor, and only Windows tells how busy it was
		_, core, _ := strings.Cut(r.Found, "quietest core ")
		_, _ = fmt.Sscanf(core, "%d%%", &busy)
		if (r.Level == Good) != (!p.full || busy >= 95) {
			t.Errorf("%+v", r)
		}
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
		t.Errorf("files were left behind: %v %v", left, err)
	}
	if now := runtime.GOMAXPROCS(0); now != before {
		t.Errorf("GOMAXPROCS stayed at %d, was %d", now, before)
	}
}

func TestLoadJudges(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	missing := filepath.Join(t.TempDir(), "missing")
	others := audio(ms, 0)
	others.Others = []dante.Flow{measured(ms, 0, 2)}
	for _, c := range []struct {
		name  string
		ctx   context.Context
		phase Phase
		s     dante.Snapshot
		want  Level
		text  string
	}{
		{"little headroom", t.Context(), Phase{}, audio(5*ms, 0), Warning, "headroom"},
		{"late on other flows", t.Context(), Phase{}, others, Warning, "2 new late packets on flows not known"},
		{"load fails", t.Context(), Phase{kind: disk}, audio(ms, 0), Unknown, "The load failed"},
		{"load fails, but late", t.Context(), Phase{kind: disk}, audio(ms, 1), Bad, "Late packets"},
		{"cancelled", cancelled, Phase{}, audio(ms, 0), Unknown, "Cancelled"},
		{"cancelled, but late", cancelled, Phase{}, audio(ms, 1), Bad, "Late packets"},
		{"no load on a core", t.Context(), Phase{full: true}, audio(ms, 0), Unknown, "proves nothing"},
	} {
		c.phase.Length = 300 * ms
		r, _ := Load{Dir: missing, Network: &fakeNetwork{c.s}}.phase(c.ctx, c.phase)
		if r.Level != c.want || !strings.Contains(r.Advice, c.text) {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

// After the first late packet or after a stop, the other phases do not run.
func TestLoadStops(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	gone := audio(time.Millisecond, 3) // listening fails after the late packet
	gone.Problem, gone.Missing = errors.New("gone"), "Gone"
	for _, c := range []struct {
		name   string
		ctx    context.Context
		stop   bool
		s      dante.Snapshot
		length time.Duration
		want   int
		advice string
	}{
		{"late packet", t.Context(), true, gone, time.Hour, 1, "The test stopped here."},
		{"late, but no packet reported", t.Context(), true, audio(10*time.Millisecond, 0), time.Millisecond, 2, "Audio may drop out."},
		{"late packet, go on", t.Context(), false, gone, time.Millisecond, 2, "Audio may drop out. Gone."},
		{"cancelled", cancelled, false, gone, time.Hour, 1, "Audio may drop out. Gone."},
	} {
		var results []Result
		l := Load{StopLate: c.stop, Network: &fakeNetwork{c.s}}
		l.Run(c.ctx, []Phase{{Length: c.length}, {Length: c.length}}, func(r Result) { results = append(results, r) })
		if len(results) != c.want || results[0].Level != Bad || !strings.HasSuffix(results[0].Advice, c.advice) {
			t.Errorf("%s: %+v", c.name, results)
		}
	}
}
