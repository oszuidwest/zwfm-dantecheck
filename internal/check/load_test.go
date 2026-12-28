package check

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

func TestPhaseResult(t *testing.T) {
	full := Phase{Name: "All cores", full: true}
	for _, c := range []struct {
		name string
		in   PhaseResult
		want Level
	}{
		{"good", PhaseResult{Phase: full, Busy: known(99.0), Share: known(30.0)}, Good},
		{"not full", PhaseResult{Phase: full, Busy: known(94.0), Share: known(30.0)}, Unknown},
		{"load unknown", PhaseResult{Phase: full, Share: known(30.0)}, Unknown},
		{"phase that leaves room", PhaseResult{Share: known(30.0)}, Good},
		{"counter unknown", PhaseResult{MissingCounts: true, Share: known(30.0)}, Unknown},
		{"no measurements", PhaseResult{Phase: full, Busy: known(99.0)}, Unknown},
		{"little headroom", PhaseResult{Share: known(50.0)}, Warning},
		{"other flows", PhaseResult{Share: known(30.0), Others: 1}, Warning},
		{"no headroom", PhaseResult{Share: known(100.0)}, Bad},
		{"late, also if the cores were not full", PhaseResult{Phase: full, Busy: known(10.0), Late: 1}, Bad},
		{"late while the load failed", PhaseResult{Late: 1, LoadErr: errors.New("gone")}, Bad},
		{"error", PhaseResult{Share: known(30.0), Err: errors.New("gone")}, Unknown},
		{"error after little headroom", PhaseResult{Share: known(50.0), Err: errors.New("gone")}, Warning},
		{"error and late packets on other flows", PhaseResult{Share: known(30.0), Others: 1, Err: errors.New("gone")}, Warning},
		{"error after no headroom", PhaseResult{Share: known(100.0), Err: errors.New("gone")}, Bad},
	} {
		if got := c.in.Result().Level; got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestPhaseResultWithoutCount(t *testing.T) {
	r := PhaseResult{Peak: time.Millisecond, Share: known(100.0), Err: errors.New("gone")}.Result()
	if !strings.Contains(r.Found, "new late packets unknown") {
		t.Errorf("%+v", r)
	}
}

func TestNewLate(t *testing.T) {
	t.Parallel()
	flow := func(key string, late uint32, counted bool) dante.Flow {
		return dante.Flow{Key: key, NewLate: late, Counted: counted}
	}
	before := []dante.Flow{flow("a", 1, true), flow("b", 0, true), flow("gone", 0, true), flow("silent", 1, true)}
	after := []dante.Flow{flow("a", 3, true), flow("b", 0, true), flow("new", 50, true), flow("silent", 4, false)}
	if late, matched := newLate(before, after); late != 55 || matched != 2 {
		t.Errorf("%d new late packets on %d flows", late, matched)
	}
}

func TestRampLevel(t *testing.T) {
	for at, want := range map[time.Duration]float64{0: 0, 9: 1, 15: 0.25, 40: 0.25} {
		if got := rampLevel(at, 16); got != want {
			t.Errorf("at %d: %v, want %v", at, got, want)
		}
	}
}

// fakeNetwork has a new heartbeat at every reading, and possibly late packets.
func fakeNetwork(late uint32) func() (dante.Snapshot, error) {
	var n uint32
	return func() (dante.Snapshot, error) {
		n++
		var count uint32
		if n > 1 {
			count = late
		}
		return dante.Snapshot{Up: true, Complete: true, Heard: time.Unix(int64(n), 0), Flows: []dante.Flow{{
			Key: "MIXER 1", Latency: time.Millisecond, LatencyAt: time.Now(), Peak: time.Second, Limit: 10 * time.Millisecond, Counted: true, NewLate: count}}}, nil
	}
}

func TestLoadRunsEveryPhase(t *testing.T) {
	before := runtime.GOMAXPROCS(0)
	dir := t.TempDir()
	phases := Phases()
	for i := range phases {
		phases[i].Length = readEvery + 100*time.Millisecond
	}
	seen := 0
	l := Load{Dir: dir, Read: fakeNetwork(0), Done: func(p PhaseResult) {
		seen++
		if p.Err != nil || p.LoadErr != nil || p.Late != 0 {
			t.Errorf("%s: %+v", p.Phase.Name, p)
		}
	}}
	if l.Run(t.Context(), phases); seen != len(phases) {
		t.Errorf("%d of %d phases reported", seen, len(phases))
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
		t.Errorf("files were left behind: %v %v", left, err)
	}
	if now := runtime.GOMAXPROCS(0); now != before {
		t.Errorf("GOMAXPROCS stayed at %d, was %d", now, before)
	}
}

func TestLoadIgnoresEarlierLatency(t *testing.T) {
	read, earlier := fakeNetwork(0), time.Now().Add(-time.Second)
	l := Load{Read: func() (dante.Snapshot, error) {
		s, err := read()
		s.Flows = append(s.Flows, dante.Flow{Key: "MIXER 2", Latency: time.Second, LatencyAt: earlier, Limit: time.Second, Counted: true})
		return s, err
	}}
	if r := l.phase(t.Context(), Phase{Length: time.Second}); r.Peak != time.Millisecond || !r.MissingPeak || r.Result().Level != Unknown {
		t.Errorf("a flow without a new measurement: %+v", r)
	}
}

func TestLoadMissingDir(t *testing.T) {
	l := Load{Dir: filepath.Join(t.TempDir(), "missing"), Read: fakeNetwork(0)}
	p := Phase{kind: disk, Length: time.Second} // only the disk threads
	if r := l.phase(t.Context(), p); !errors.Is(r.LoadErr, os.ErrNotExist) || r.Result().Level != Unknown {
		t.Errorf("without a folder: %+v", r)
	}
}

func TestLoadReportsLatePackets(t *testing.T) {
	r := Load{Read: fakeNetwork(3)}.phase(t.Context(), Phase{Length: time.Millisecond}).Result()
	if r.Level != Bad || !strings.Contains(r.Found, "3 new late packets") {
		t.Errorf("%+v", r)
	}
}

func TestLoadStopsAtLatePacket(t *testing.T) {
	t.Parallel()
	for stop, want := range map[bool]int{true: 1, false: 2} {
		var results []Result
		l := Load{StopLate: stop, Read: fakeNetwork(3), Done: func(p PhaseResult) { results = append(results, p.Result()) }}
		length := time.Hour
		if !stop {
			length = time.Millisecond
		}
		if l.Run(t.Context(), []Phase{{Length: length}, {Length: length}}); len(results) != want ||
			results[0].Level != Bad || strings.Contains(results[0].Advice, "The test stopped here.") != stop {
			t.Errorf("stop %v: %+v", stop, results)
		}
	}
}

// The measurements stop after the late packet. The test should still end.
func TestLoadStopsWithoutFinalReading(t *testing.T) {
	t.Parallel()
	for name, last := range map[string]func(dante.Snapshot) (dante.Snapshot, error){
		"no message": func(dante.Snapshot) (dante.Snapshot, error) { return dante.Snapshot{}, errors.New("gone") },
		"flow is gone": func(s dante.Snapshot) (dante.Snapshot, error) {
			s.Flows = []dante.Flow{{Key: "other", Counted: true}}
			return s, nil
		},
	} {
		read, count := fakeNetwork(3), 0
		var results []Result
		l := Load{StopLate: true, Done: func(p PhaseResult) { results = append(results, p.Result()) }, Read: func() (dante.Snapshot, error) {
			s, err := read()
			if count++; count > 2 {
				return last(s)
			}
			return s, err
		}}
		if l.Run(t.Context(), []Phase{{Length: time.Hour}, {Length: time.Hour}}); len(results) != 1 || results[0].Level != Bad {
			t.Errorf("%s: %+v", name, results)
		}
	}
}

// Dante on this PC goes silent, and after the phase another device still reports late packets.
func TestLoadCountsLateWhileSilent(t *testing.T) {
	read, count := fakeNetwork(0), 0
	l := Load{Read: func() (dante.Snapshot, error) {
		s, err := read()
		if count++; count > 2 {
			s.Up, s.Flows[0].NewLate = false, 3
		}
		return s, err
	}}
	if r := l.phase(t.Context(), Phase{Length: time.Millisecond}); r.Late != 3 || r.Result().Level != Bad {
		t.Errorf("%+v", r)
	}
}

// Something is gone during the phase, and back afterwards.
func TestLoadInterrupted(t *testing.T) {
	for _, c := range []struct {
		name      string
		interrupt func(*dante.Snapshot) error
		want      Level // without late packets
	}{
		{"nothing", func(*dante.Snapshot) error { return nil }, Good},
		{"adapter", func(s *dante.Snapshot) error { *s = dante.Snapshot{}; return errors.New("adapter gone") }, Unknown},
		{"this PC", func(s *dante.Snapshot) error { s.Up = false; return nil }, Unknown},
		{"receiver", func(s *dante.Snapshot) error { s.Flows[0].Counted = false; return nil }, Unknown},
	} {
		for late, want := range map[uint32]Level{0: c.want, 3: Bad} {
			synctest.Test(t, func(t *testing.T) {
				read, count := fakeNetwork(late), 0
				l := Load{Read: func() (dante.Snapshot, error) {
					s, err := read()
					if count++; count == 3 {
						err = c.interrupt(&s)
					}
					return s, err
				}}
				if r := l.phase(t.Context(), Phase{Length: 5 * readEvery}); r.Result().Level != want {
					t.Errorf("%s gone, %d late packets: %+v", c.name, late, r)
				}
			})
		}
	}
}

// A flow starts during the phase, or its sender becomes known and it is this PC.
func TestLoadFindsFlow(t *testing.T) {
	for _, isKnown := range []bool{false, true} {
		read, count := fakeNetwork(3), 0
		l := Load{StopLate: true, Read: func() (dante.Snapshot, error) {
			s, err := read()
			if count++; count == 1 {
				if isKnown {
					s.Others = s.Flows
				}
				s.Flows = nil
			}
			return s, err
		}}
		if r := l.phase(t.Context(), Phase{Length: time.Hour}); r.Late != 3 {
			t.Errorf("%+v", r)
		}
	}
}

func TestLoadNeedsHeartbeats(t *testing.T) {
	still := func() (dante.Snapshot, error) {
		return dante.Snapshot{Up: true, Heard: time.Unix(1, 0), Flows: []dante.Flow{{}}}, nil
	}
	r := Load{Read: still}.phase(t.Context(), Phase{Length: time.Millisecond}).Result()
	if r.Level != Unknown || !strings.Contains(r.Found, "No recent Dante") {
		t.Errorf("%+v", r)
	}
}

func TestLoadStops(t *testing.T) {
	for late, want := range map[uint32]Level{0: Unknown, 3: Bad} {
		ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
		defer cancel()
		var results []Result
		l := Load{Dir: t.TempDir(), Read: fakeNetwork(late), Done: func(p PhaseResult) { results = append(results, p.Result()) }}
		if l.Run(ctx, Phases()); len(results) != 1 || results[0].Level != want || (results[0].Found == "Cancelled") != (late == 0) {
			t.Errorf("%d late: %+v", late, results)
		}
	}
}
