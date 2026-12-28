package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/simulate"
)

// studio returns the options to check the simulated STUDIO-PC.
func studio(t *testing.T) options {
	t.Helper()
	adapter, groups := simulate.Start(t)
	return options{adapter: adapter, groups: groups, duration: 4 * time.Second}
}

func TestReport(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.phases = []check.Phase{{Name: "Quiet", Length: 2 * time.Second}}
	o.pause = 2 * time.Second
	var out strings.Builder
	if err := report(t.Context(), &out, o); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	contains(t, text, "Measured for", "Driver", "Dante devices", "Latency", "of the latency setting", "Stress test", "Quiet", "\nResult: ")
	if strings.Contains(text, "status messages from Dante on this PC") {
		t.Errorf("the simulated PC was not heard\n%s", text)
	}
}

func TestReportStopsEarly(t *testing.T) {
	t.Parallel()
	o := studio(t)
	o.duration, o.phases = time.Hour, check.Phases()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var out strings.Builder
	if err := report(ctx, &out, o); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, "Stopped.") || !strings.Contains(text, "Result: ") || strings.Contains(text, "Stress test") {
		t.Errorf("after a stop, only the results so far belong here\n%s", text)
	}
}

func TestCommandRefuses(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"--text", "--adapter", "does not exist"}, {"--text", "--adapter", simulate.Loopback(t).Name}, {"something"},
	} {
		if err := command(t.Context(), args, &strings.Builder{}); err == nil {
			t.Errorf("%v must be an error", args)
		}
	}
}
