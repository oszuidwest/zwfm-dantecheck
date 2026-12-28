package dante_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
	"github.com/oszuidwest/zwfm-dantecheck/internal/simulate"
)

// follow listens to the simulated devices until ok, or until it takes too long.
func follow(t *testing.T, change func(*dante.Adapter), ok func(dante.Snapshot) bool) dante.Snapshot {
	t.Helper()
	adapter, groups := simulate.Start(t)
	if change != nil {
		change(&adapter)
	}
	n, err := dante.NewNetwork(adapter, groups)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	var wg sync.WaitGroup
	defer func() { stop(); wg.Wait() }()
	wg.Go(func() { n.Run(ctx) })
	for {
		s, err := n.Snapshot()
		if err == nil && ok(s) {
			return s
		}
		if ctx.Err() != nil {
			t.Fatalf("this did not come: %+v, %v", s, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRun(t *testing.T) {
	t.Parallel()
	s := follow(t, nil, func(s dante.Snapshot) bool {
		known := 0
		for _, f := range s.Flows {
			if f.Limit > 0 && f.Counted {
				known++
			}
		}
		return s.Up && s.Complete && known == 3 && len(s.Others) == 1 && s.Others[0].NewLate > 0 && len(s.FewMessages) == 0
	})
	want := map[string]time.Duration{"STUDIO-PC to MIXER, flow 2": 10, "MIXER to STUDIO-PC, flow 1": 4, "PLAYER to STUDIO-PC, flow 2": 4}
	for _, f := range s.Flows {
		if want[f.Name()]*time.Millisecond != f.Limit || f.NewLate != 0 || f.Peak <= 0 || f.Peak != f.Latency || f.PeakAt.IsZero() {
			t.Errorf("%+v", f)
		}
	}
	if o := s.Others[0]; o.Name() != "PLAYER to MIXER, flow 1" || o.Late <= 120+o.NewLate {
		t.Errorf("%+v", o)
	}
	if len(s.Devices) != 2 || s.Devices[0].Name != "MIXER" || s.Devices[1].Name != "PLAYER" {
		t.Fatalf("%+v", s.Devices)
	}
	for _, d := range s.Devices {
		if d.Address != "127.0.0.1" || d.Outside || d.Silent || d.Received != 100 {
			t.Errorf("%+v", d)
		}
	}
}

// Without Dante on this PC, the other devices are still heard.
func TestRunWithoutDante(t *testing.T) {
	t.Parallel()
	s := follow(t, func(a *dante.Adapter) { a.HardwareAddr[5] = 9 }, func(s dante.Snapshot) bool { return len(s.Devices) == 3 })
	if s.Up || !s.Heard.IsZero() || len(s.Flows) > 0 {
		t.Errorf("%+v", s)
	}
}

func TestNewNetworkNeedsMAC(t *testing.T) {
	t.Parallel()
	if _, err := dante.NewNetwork(dante.Adapter{}, dante.StandardGroups()); err == nil {
		t.Error("without a MAC address, Dante on this PC cannot be recognized")
	}
}
