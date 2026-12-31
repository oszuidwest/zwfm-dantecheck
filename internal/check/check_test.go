package check

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
	"github.com/oszuidwest/zwfm-dantecheck/internal/simulate"
)

func known[T any](v T) Fact[T] { return From(v, nil) }

// healthy is a PC where everything is fine.
func healthy() Facts {
	return Facts{
		Medium:      known(Wired),
		Speed:       known(Speed{Mbit: 1000}),
		Address:     known(Address{Subnet: netip.MustParsePrefix("192.0.2.0/24")}),
		Driver:      known(Driver{File: "nic.sys", Version: "1.2", Provider: "Maker"}),
		FlowControl: known(Setting{"Flow Control", "0"}),
		Savings:     known([]Setting{{"Energy-Efficient Ethernet", "0"}}),
		PowerOff:    known(false),
		Drops:       known(Drops{}),
		Plan:        known(Plan{Name: "High performance", Minimum: 100}),
		Sleep:       known(Sleep{}),
		FastBoot:    known(false),
		CPULimit:    known(100.0),
		DeepSleep:   known(0.0),
		Throttle:    known(false),
		Soundcard:   known([]string(nil)),
		Network: known(dante.Snapshot{
			Up: true, Heard: time.Unix(1, 0), Flows: []dante.Flow{measured(2*time.Millisecond, 0, 0)},
			Devices: []dante.Device{{Name: "PLAYER", Received: 100}, {Name: "MIXER", Received: 100}},
		}),
	}
}

// measured is a flow with a latency setting of 10 ms.
func measured(peak time.Duration, late, newLate uint32) dante.Flow {
	return dante.Flow{Peak: peak, Limit: 10 * time.Millisecond, Late: late, Counted: true, NewLate: newLate}
}

func TestJudgeHealthy(t *testing.T) {
	for _, r := range Judge(healthy()) {
		if r.Level != Good || r.Advice != "" {
			t.Errorf("%s: %s %q, advice %q", r.Name, r.Level, r.Found, r.Advice)
		}
	}
}

func TestJudgeUnknownIsNeverGood(t *testing.T) {
	results := Judge(Facts{Driver: From(Driver{}, errors.New("access denied"))})
	for _, r := range results {
		if r.Level != Unknown {
			t.Errorf("%s: %s", r.Name, r.Level)
		}
	}
	if results[3].Found != "Access denied" {
		t.Errorf("the reason is missing: %q", results[3].Found)
	}
	if Worst(results) != Unknown || Worst(nil) != Unknown {
		t.Error("without facts the verdict must be unknown")
	}
}

func TestJudge(t *testing.T) {
	flows := func(missing string, all ...dante.Flow) func(*Facts) {
		return func(f *Facts) { f.Network.Value.Flows, f.Network.Value.Missing = all, missing }
	}
	cores := func(class uint8, limits ...float64) (all []core) {
		for _, limit := range limits {
			all = append(all, core{"", class, limit})
		}
		return all
	}
	limited := func(all ...[]core) func(*Facts) {
		return func(f *Facts) { f.CPULimit = From(lowestLimit(fastest(slices.Concat(all...)))) }
	}
	const ms = time.Millisecond
	deepSleep := func(missing string, all ...dante.Flow) func(*Facts) {
		return func(f *Facts) { f.DeepSleep.Value = 99; flows(missing, all...)(f) }
	}
	for _, c := range []struct {
		name   string
		change func(*Facts)
		row    string
		want   Level
		text   string
	}{
		{"USB", func(f *Facts) { f.Medium.Value = USB }, "Adapter type", Warning, "USB"},
		{"Wi-Fi", func(f *Facts) { f.Medium.Value = WiFi }, "Adapter type", Bad, "Wi-Fi"},
		{"Bluetooth", func(f *Facts) { f.Medium.Value = Bluetooth }, "Adapter type", Bad, "Bluetooth"},
		{"network bridge", func(f *Facts) { f.Medium.Value = Virtual }, "Adapter type", Unknown, "Not a PCI or USB"},
		{"slow port", func(f *Facts) { f.Speed.Value.Mbit = 100 }, "Link speed", Bad, "100 Mbps"},
		{"fixed at a low speed", func(f *Facts) { f.Speed.Value = Speed{100, "Speed & Duplex"} }, "Link speed", Bad, "fixed speed"},
		{"fixed at a high speed", func(f *Facts) { f.Speed.Value.Fixed = "Speed & Duplex" }, "Link speed", Good, "1 Gbps"},
		{"two adapters in a subnet", func(f *Facts) { f.Address.Value.Shared = []string{"LAN"} }, "IP subnet", Warning, "overlaps with: LAN"},
		{"newer kind of driver", func(f *Facts) { f.Driver.Value.Cx = true }, "Driver", Warning, "NetAdapterCx"},
		{"flow control", func(f *Facts) { f.FlowControl.Value.Value = "3" }, "Flow Control", Warning, "Enabled"},
		{"power saving", func(f *Facts) { f.Savings.Value = []Setting{{"EEE", "1"}, {"GigaLite", "0"}} }, "Power-saving options", Warning, "Enabled: EEE"},
		{"no known options", func(f *Facts) { f.Savings.Value = nil }, "Power-saving options", Unknown, "No known"},
		{"adapter may turn off", func(f *Facts) { f.PowerOff.Value = true }, "Power Management", Warning, "can turn off"},
		{"discarded packets", func(f *Facts) { f.Drops.Value.Discards = 3 }, "Packet errors", Warning, "3 discarded"},
		{"counters rise", func(f *Facts) { f.Drops.Value = Drops{Discards: 5, New: 2} }, "Packet errors", Warning, ". 2 during this check"},
		{"economical plan", func(f *Facts) { f.Plan.Value.Minimum = 5 }, "Power plan", Warning, "5%"},
		{"goes to sleep", func(f *Facts) { f.Sleep.Value.Standby = 30 * time.Minute }, "Sleep", Warning, "Sleep after 30 min"},
		{"hibernates", func(f *Facts) { f.Sleep.Value.Hibernate = 3 * time.Hour }, "Sleep", Warning, "Hibernate after 3 h"},
		{"fast startup", func(f *Facts) { f.FastBoot.Value = true }, "Fast startup", Warning, "On"},
		{"limited processor", func(f *Facts) { f.CPULimit.Value = 60 }, "Processor performance limit", Warning, "60%"},
		// Measured on an i5-1235U without a limit.
		{"efficiency cores", limited(cores(1, 100, 100, 100, 100), cores(0, 69, 69, 69, 69, 69, 69, 69, 69)), "Processor performance limit", Good, "No limit"},
		{"limited, with efficiency cores", limited(cores(0, 52, 52), cores(1, 75, 75)), "Processor performance limit", Warning, "75%"},
		{"equal cores", limited(cores(0, 100, 100, 100, 100)), "Processor performance limit", Good, "No limit"},
		{"one limited core", limited(cores(0, 100, 100, 80, 100)), "Processor performance limit", Warning, "80%"},
		{"no cores", limited(), "Processor performance limit", Unknown, "No valid"},
		{"no limit read", limited(cores(0, 100, 0)), "Processor performance limit", Unknown, "No valid"},
		{"negative limit", limited(cores(0, -1, 100)), "Processor performance limit", Unknown, "No valid"},
		{"deep sleep", deepSleep("", measured(ms, 0, 0)), "Processor sleep states", Good, "99% of the time, no late packets"},
		{"deep sleep, late earlier", deepSleep("", measured(ms, 7, 0)), "Processor sleep states", Good, "no late packets"},
		{"deep sleep, late now", deepSleep("", measured(ms, 0, 1)), "Processor sleep states", Warning, "packets are late"},
		{"deep sleep, little headroom", deepSleep("", measured(5*ms, 0, 0)), "Processor sleep states", Warning, "packets are late or close"},
		{"deep sleep, not complete", deepSleep("Something", measured(ms, 0, 0)), "Processor sleep states", Unknown, "not fully measured"},
		{"deep sleep, no flows", deepSleep("No audio flows"), "Processor sleep states", Unknown, "not fully measured"},
		{"deep sleep, no network", func(f *Facts) { f.DeepSleep.Value, f.Network = 99, Fact[dante.Snapshot]{} }, "Processor sleep states", Unknown, "not fully measured"},
		{"almost no deep sleep, but late", func(f *Facts) { f.DeepSleep.Value = 0.9; flows("", measured(ms, 0, 1))(f) }, "Processor sleep states", Good, "No deep sleep"},
		{"no deep sleep because of the plan", func(f *Facts) { f.Plan.Value.NoDeep = true }, "Processor sleep states", Good, "limited by the power plan"},
		{"deep sleep not read", func(f *Facts) { f.DeepSleep = From(0.0, errors.New("no counter")) }, "Processor sleep states", Unknown, "No counter"},
		{"network throttling", func(f *Facts) { f.Throttle.Value = true }, "Network throttling", Warning, "On"},
		{"stopped service", func(f *Facts) { f.Soundcard.Value = []string{"dvs.manager"} }, "Dante Virtual Soundcard", Bad, "dvs.manager"},

		{"nobody heard", func(f *Facts) { f.Network.Value.Devices = nil }, "Dante devices", Unknown, "No status messages from other"},
		{"went silent", func(f *Facts) { f.Network.Value.FewMessages = []string{"MIXER"} }, "Dante devices", Unknown, "Too few recent status messages from MIXER"},
		{"messages lost", func(f *Facts) { f.Network.Value.Devices[1].Received = 89 }, "Dante devices", Warning, "89%"},
		{"just too few messages", func(f *Facts) { f.Network.Value.Devices[1].Received = 89.7 }, "Dante devices", Warning, "89%"},
		{"just enough messages", func(f *Facts) { f.Network.Value.Devices[1].Received = 90 }, "Dante devices", Good, "90%"},
		{"other subnet", func(f *Facts) {
			f.Network.Value.Devices[1] = dante.Device{Name: "MIXER", Address: "169.254.3.4", Outside: true, Received: 100}
		}, "Dante devices", Bad, "MIXER (169.254.3.4)"},

		{"PC without Dante", func(f *Facts) {
			f.Network.Value.Heard, f.Network.Value.Up, f.Network.Value.Missing = time.Time{}, false, "Not heard" // but a receiver asked for its audio
		}, "Latency", Unknown, "1 flow."},
		{"Dante on this PC is gone", func(f *Facts) { f.Network.Value.Up, f.Network.Value.Missing = false, "Gone" }, "Latency", Bad, "Gone"},
		{"no flows", flows("No audio flows"), "Latency", Unknown, "No audio flows"},
		{"no latency", flows("Latency", dante.Flow{}), "Latency", Unknown, "No latency measured"},
		{"setting unknown", flows("Setting", dante.Flow{Peak: 2 * ms}, dante.Flow{Peak: ms}), "Latency", Unknown, "Peak latency up to 2.0 ms with an unknown latency setting"},
		{"one setting unknown", flows("Setting", dante.Flow{Peak: 8 * ms}, dante.Flow{Peak: ms}, measured(2*ms, 0, 0)), "Latency", Unknown, "Peak latency up to 20% of the latency setting (2.0 ms), peak latency up to 8.0 ms with an unknown latency setting, 0 new late packets reported"},
		{"setting unknown, but late", flows("Setting", dante.Flow{Peak: ms, NewLate: 1}), "Latency", Bad, "1 new late"},
		{"not complete", flows("Something", measured(ms, 0, 0)), "Latency", Unknown, "0 new late"},
		{"not complete, little headroom", flows("Something", measured(5*ms, 0, 0)), "Latency", Warning, "50%"},
		{"not complete, late", flows("Something", measured(ms, 0, 1)), "Latency", Bad, "1 new late"},
		{"the flow with the least headroom", flows("", measured(4*ms, 0, 0), dante.Flow{Peak: 3 * ms, Limit: 6 * ms}, dante.Flow{Peak: 5 * ms}, measured(ms, 0, 0)), "Latency", Warning, "Peak latency up to 50% of the latency setting (3.0 ms)"},
		{"setting unknown, other flow tight", flows("Setting", measured(6*ms, 0, 0), dante.Flow{Peak: ms}), "Latency", Warning, "60%"},
		{"rounds down", flows("", measured(4979*time.Microsecond, 0, 0)), "Latency", Good, "up to 49%"},
		{"no headroom", flows("", measured(10*ms, 0, 0)), "Latency", Bad, "100%"},
		{"late now", flows("", measured(ms, 9, 2), measured(ms, 0, 0), measured(ms, 0, 1)), "Latency", Bad, "3 flows. Peak latency up to 10% of the latency setting (1.0 ms), 3 new late packets reported"},
		{"late earlier", flows("", measured(ms, 7, 0)), "Latency", Warning, "0 new late"},
		{"late earlier, setting unknown", flows("Setting", dante.Flow{Peak: ms, Late: 7, Counted: true}), "Latency", Warning, "Peak latency up to 1.0 ms with an unknown latency setting"},
		{"late earlier, old count", flows("Old", dante.Flow{Peak: ms, Limit: 10 * ms, Late: 7}), "Latency", Warning, "0 new late"},
		{"listening failed", func(f *Facts) {
			f.Network.Value.ListenFailed, f.Network.Value.Up = true, false
			f.Network.Value.Missing = "Gone"
		}, "Latency", Unknown, "0 new late"},
		{"PC without Dante, but late", func(f *Facts) {
			f.Network.Value = dante.Snapshot{Missing: "Not heard", Flows: []dante.Flow{measured(ms, 0, 1)}}
		}, "Latency", Bad, "1 new late"},
		{"listening failed, but late", func(f *Facts) {
			f.Network.Value = dante.Snapshot{ListenFailed: true, Missing: "Gone", Flows: []dante.Flow{measured(ms, 0, 1)}}
		}, "Latency", Bad, "1 new late"},
		{"listening failed, devices", func(f *Facts) { f.Network.Value.ListenFailed, f.Network.Value.Missing = true, "Gone" }, "Dante devices", Unknown, "Gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := healthy()
			c.change(&f)
			for _, r := range Judge(f) {
				if r.Name == c.row {
					complete := f.Network.Value.Missing == "" || strings.Contains(r.Found+r.Advice, f.Network.Value.Missing)
					if r.Level != c.want || !strings.Contains(r.Found, c.text) || !complete {
						t.Errorf("%s %q, want %s with %q", r.Level, r.Found, c.want, c.text)
					}
					if fix := strings.Contains(r.Advice, "dvs.manager"); r.Name == "Latency" && r.Level == Bad && r.Symptom == fix {
						t.Errorf("symptom %v with %q", r.Symptom, r.Advice)
					}
					return
				}
			}
			t.Errorf("row %q is missing", c.row)
		})
	}
}

func TestRecountWithoutAdapter(t *testing.T) {
	t.Parallel()
	f := Facts{Drops: known(Drops{Discards: 5, New: 5})}
	f.Recount(net.Interface{})
	if !f.Drops.Known || f.Drops.Value.New != 5 {
		t.Errorf("%+v", f.Drops)
	}
}

func TestDropsUntil(t *testing.T) {
	t.Parallel()
	for now, want := range map[Drops]uint64{{Discards: 4}: 0, {Discards: 4, Errors: 3}: 3, {Discards: 1}: 1} { // at last it started again
		if got := (Drops{Discards: 3, Errors: 1}).until(now); got != want {
			t.Errorf("to %+v: %d", now, got)
		}
	}
}

func TestWorst(t *testing.T) {
	t.Parallel()
	var results []Result
	for _, level := range []Level{Good, Unknown, Warning, Bad} {
		results = append(results, Result{Level: level})
		if got := Worst(results); got != level {
			t.Errorf("up to %s: %s", level, got)
		}
	}
}

func TestOverlaps(t *testing.T) {
	t.Parallel()
	subnet := netip.MustParsePrefix("192.0.2.0/24")
	for text, want := range map[string]bool{"192.0.2.7/24": true, "192.0.0.1/16": true, "192.0.3.7/24": false, "fe80::1/64": false} {
		ip, n, err := net.ParseCIDR(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := overlaps(subnet, []net.Addr{&net.IPNet{IP: ip, Mask: n.Mask}}); got != want {
			t.Errorf("%s: %v", text, got)
		}
	}
}

func TestReadAddress(t *testing.T) {
	t.Parallel()
	adapter := simulate.Loopback(t)
	if a, err := readAddress(adapter); err != nil || a.Subnet != adapter.Subnet || slices.Contains(a.Shared, adapter.Name) {
		t.Errorf("%+v, %v", a, err)
	}
}
