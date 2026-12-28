package check

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// fakeNetwork gives the same snapshot at every reading. A Restart forgets what was before.
type fakeNetwork struct {
	mu sync.Mutex
	s  dante.Snapshot
}

func (n *fakeNetwork) Restart() { n.set(func(s *dante.Snapshot) { s.Missing = "" }) }

func (n *fakeNetwork) Snapshot() (s dante.Snapshot) {
	n.set(func(now *dante.Snapshot) { s = *now })
	return s
}

func (n *fakeNetwork) set(change func(*dante.Snapshot)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change(&n.s)
}

func audio(peak time.Duration, late uint32) dante.Snapshot {
	return dante.Snapshot{Missing: "Something from before", Flows: []dante.Flow{measured(peak, 0, late)}}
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
		p.Length, p.full = 300*time.Millisecond, false // a busy test machine does not prove a full load
		if r := (Load{Dir: dir, Network: &fakeNetwork{s: audio(time.Millisecond, 0)}}).Run(t.Context(), p); r.Level != Good {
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
		r := Load{Dir: missing, Network: &fakeNetwork{s: c.s}}.Run(c.ctx, c.phase)
		if r.Level != c.want || !strings.Contains(r.Advice, c.text) {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

func TestLoadStopsAtLatePacket(t *testing.T) {
	t.Parallel()
	n := &fakeNetwork{s: audio(time.Millisecond, 0)}
	time.AfterFunc(300*time.Millisecond, func() { n.set(func(s *dante.Snapshot) { *s = audio(time.Millisecond, 3) }) })
	r := Load{StopLate: true, Network: n}.Run(t.Context(), Phase{Length: time.Hour})
	if r.Level != Bad || !strings.Contains(r.Found, "3 new late packets") || !strings.Contains(r.Advice, "The test stopped here.") {
		t.Errorf("%+v", r)
	}
}
