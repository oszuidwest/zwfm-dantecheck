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
		Throttle:    known(false),
		Soundcard:   known(Soundcard{Version: "4.5"}),
		Network: known(dante.Snapshot{
			Up: true, Heard: time.Unix(1, 0), Complete: true, Flows: []dante.Flow{measured(2*time.Millisecond, 0, 0)},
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
	flows := func(all ...dante.Flow) func(*Facts) {
		return func(f *Facts) { f.Network.Value.Flows = all }
	}
	const ms = time.Millisecond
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
		{"network bridge", func(f *Facts) { f.Medium.Value = Virtual }, "Adapter type", Unknown, "Not a standard"},
		{"slow port", func(f *Facts) { f.Speed.Value.Mbit = 100 }, "Link speed", Bad, "100 Mbps"},
		{"fixed at a low speed", func(f *Facts) { f.Speed.Value = Speed{100, "Speed & Duplex"} }, "Link speed", Bad, "set by hand"},
		{"fixed at a high speed", func(f *Facts) { f.Speed.Value.Fixed = "Speed & Duplex" }, "Link speed", Good, "1 Gbps"},
		{"two adapters in a subnet", func(f *Facts) { f.Address.Value.Shared = []string{"LAN"} }, "IP subnet", Warning, "overlaps with: LAN"},
		{"newer kind of driver", func(f *Facts) { f.Driver.Value.Cx = true }, "Driver", Warning, "NetAdapterCx"},
		{"flow control", func(f *Facts) { f.FlowControl.Value.Value = "3" }, "Flow Control", Warning, "Enabled"},
		{"power saving", func(f *Facts) { f.Savings.Value = []Setting{{"EEE", "1"}, {"GigaLite", "0"}} }, "Power-saving options", Warning, "Enabled: EEE"},
		{"no known options", func(f *Facts) { f.Savings.Value = nil }, "Power-saving options", Unknown, "No known"},
		{"adapter may turn off", func(f *Facts) { f.PowerOff.Value = true }, "Power Management", Warning, "can turn off"},
		{"discarded packets", func(f *Facts) { f.Drops.Value.Discards = 3 }, "Packet errors", Warning, "3 discarded"},
		{"counters rise", func(f *Facts) { f.Drops.Value = Drops{Discards: 5, New: 2} }, "Packet errors", Warning, "2 during this check"},
		{"economical plan", func(f *Facts) { f.Plan.Value.Minimum = 5 }, "Power plan", Warning, "5%"},
		{"goes to sleep", func(f *Facts) { f.Sleep.Value.Standby = 30 * time.Minute }, "Sleep", Warning, "Sleep after 30 min"},
		{"hibernates", func(f *Facts) { f.Sleep.Value.Hibernate = 3 * time.Hour }, "Sleep", Warning, "Hibernate after 3 h"},
		{"fast startup", func(f *Facts) { f.FastBoot.Value = true }, "Fast startup", Warning, "On"},
		{"limited processor", func(f *Facts) { f.CPULimit.Value = 79 }, "Processor performance limit", Warning, "79%"},
		{"network throttling", func(f *Facts) { f.Throttle.Value = true }, "Network throttling", Warning, "On"},
		{"stopped service", func(f *Facts) { f.Soundcard.Value.Stopped = []string{"dvs.manager"} }, "Dante Virtual Soundcard", Bad, "dvs.manager"},

		{"nobody heard", func(f *Facts) { f.Network.Value.Devices = nil }, "Dante devices", Unknown, "No other"},
		{"went silent", func(f *Facts) { f.Network.Value.FewMessages = []string{"MIXER"} }, "Dante devices", Unknown, "Too few recent status messages from MIXER"},
		{"messages lost", func(f *Facts) { f.Network.Value.Devices[1].Received = 89 }, "Dante devices", Warning, "89%"},
		{"just too few messages", func(f *Facts) { f.Network.Value.Devices[1].Received = 89.7 }, "Dante devices", Warning, "89%"},
		{"just enough messages", func(f *Facts) { f.Network.Value.Devices[1].Received = 90 }, "Dante devices", Good, "90%"},
		{"other subnet", func(f *Facts) {
			f.Network.Value.Devices[1] = dante.Device{Name: "MIXER", Address: "169.254.3.4", Outside: true, Received: 100}
		}, "Dante devices", Bad, "MIXER (169.254.3.4)"},

		{"PC without Dante", func(f *Facts) { f.Network.Value.Up, f.Network.Value.Heard = false, time.Time{} }, "Latency", Unknown, "heard from this PC"},
		{"Dante on this PC is gone", func(f *Facts) { f.Network.Value.Up = false }, "Latency", Bad, "No recent"},
		{"no flows", flows(), "Latency", Unknown, "No audio flows"},
		{"no latency", flows(measured(0, 0, 0)), "Latency", Unknown, "latency unknown"},
		{"setting unknown", flows(dante.Flow{Peak: 2 * ms, Counted: true}), "Latency", Unknown, "2.0 ms"},
		{"setting unknown but late", flows(dante.Flow{Peak: ms, Late: 1, Counted: true, NewLate: 1}), "Latency", Bad, "1 new late"},
		{"setting unknown, other flow tight", flows(measured(6*ms, 0, 0), dante.Flow{Peak: ms, Counted: true}), "Latency", Warning, "6.0 ms"},
		{"counter unknown", flows(dante.Flow{Peak: 2 * ms, Limit: 10 * ms}), "Latency", Unknown, "new late packets unknown"},
		{"late with a missing counter", flows(measured(ms, 9, 2), dante.Flow{Peak: ms, Limit: 10 * ms}), "Latency", Bad, "at least 2 new late packets"},
		{"flows may be missing", func(f *Facts) { f.Network.Value.Complete = false }, "Latency", Unknown, "some flows from this PC may be missing"},
		{"just enough headroom", flows(measured(4900*time.Microsecond, 0, 0)), "Latency", Good, "49% of the latency setting (4.9 ms)"},
		{"rounds well", flows(measured(2900*time.Microsecond, 0, 0)), "Latency", Good, "up to 29%"},
		{"rounds to half", flows(measured(4979*time.Microsecond, 0, 0)), "Latency", Good, "up to 49%"},
		{"little headroom", flows(measured(5*ms, 0, 0)), "Latency", Warning, "50%"},
		{"no headroom", flows(measured(10*ms, 0, 0)), "Latency", Bad, "100%"},
		{"late now", flows(measured(ms, 9, 2)), "Latency", Bad, "2 new late"},
		{"late earlier, setting unknown", flows(dante.Flow{Peak: ms, Late: 7, Counted: true}), "Latency", Warning, "0 new late"},
		{"late earlier, setting known", flows(measured(ms, 7, 0)), "Latency", Warning, "0 new late"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := healthy()
			c.change(&f)
			for _, r := range Judge(f) {
				if r.Name == c.row {
					if r.Level != c.want || !strings.Contains(r.Found, c.text) {
						t.Errorf("%s %q, want %s with %q", r.Level, r.Found, c.want, c.text)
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
	for _, c := range []struct {
		before, now Drops
		want        uint64
	}{
		{Drops{}, Drops{}, 0},
		{Drops{Discards: 3, Errors: 1}, Drops{Discards: 4, Errors: 3}, 3},
		{Drops{Discards: 9}, Drops{Discards: 2}, 2}, // started again
	} {
		if got := c.before.until(c.now); got != c.want {
			t.Errorf("from %+v to %+v: %d", c.before, c.now, got)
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

func TestHighest(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	tight, unknown := dante.Flow{Peak: 3 * ms, Limit: 6 * ms}, dante.Flow{Peak: 4 * ms}
	for _, c := range []struct {
		flows []dante.Flow
		peak  time.Duration
		share float64
		known bool
	}{
		{nil, 0, 0, false},
		{[]dante.Flow{{Limit: ms}}, 0, 0, false},
		{[]dante.Flow{tight, {Peak: 4 * ms, Limit: 10 * ms}, {}}, 3 * ms, 50, true},
		{[]dante.Flow{unknown, tight}, 4 * ms, 50, false},
	} {
		peak, share := highest(c.flows)
		if peak != c.peak || share.Value != c.share || share.Known != c.known || share.Known == (share.Why != "") {
			t.Errorf("%+v: %v, %+v", c.flows, peak, share)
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
