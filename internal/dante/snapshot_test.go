package dante

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

const pcID, mixerID = "020000fffe000003", "020000fffe000001"

var (
	start     = time.Unix(1_000_000, 0)
	mixerAddr = netip.MustParseAddr("192.0.2.10")
)

// testNetwork is the network as seen from the PC, before any message.
func testNetwork() *Network {
	return &Network{
		id: pcID, adapter: Adapter{Subnet: netip.MustParsePrefix("192.0.2.0/24")},
		devices: map[string]*device{}, announced: map[string]*announcement{},
	}
}

// hear processes a heartbeat with one flow.
func (n *Network) hear(now time.Time, id string, number uint16, latency time.Duration, late uint32) {
	n.receive(now, mixerAddr, &heartbeat{id: id, sequence: number, slots: 1, latency: map[int]time.Duration{0: latency}, late: map[int]uint32{0: late}})
}

func TestFlowSinceListening(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	const ms = time.Millisecond
	for i, c := range []struct {
		after   time.Duration
		latency time.Duration
		late    uint32
		newLate uint32
		peak    time.Duration
	}{
		{0, 2 * ms, 100, 0, 2 * ms}, // the first count is where we start
		{time.Second, 5 * ms, 107, 7, 5 * ms},
		{5 * time.Hour, 3 * ms, 107, 7, 5 * ms},            // nothing is forgotten
		{5*time.Hour + time.Second, 2 * ms, 4, 11, 5 * ms}, // the receiver restarted
	} {
		now := start.Add(c.after)
		n.hear(now, pcID, uint16(i), c.latency, c.late)
		s := n.snapshot(now)
		if f := s.Flows[0]; f.Latency != c.latency || f.Late != c.late || f.NewLate != c.newLate || f.Peak != c.peak {
			t.Errorf("step %d: %+v", i, f)
		}
	}
	now := start.Add(5*time.Hour + 12*time.Second)
	if s := n.snapshot(now); s.Up || s.Flows[0].Latency != 0 || s.Flows[0].Counted || s.Flows[0].PeakAt != start.Add(time.Second) {
		t.Errorf("after 11 seconds of silence: %+v", s)
	}
}

// Everything that is missing has a name, and a new measurement starts clean.
func TestMissing(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	flows := []rxFlow{{1, 10 * ms, []int{1}}}
	fromPC := &setup{senders: []string{"pc"}, slots: 1, flows: flows}
	for _, c := range []struct {
		name   string
		change func(n *Network)
		want   string
		own    int
	}{
		{"nothing", func(*Network) {}, "", 2},
		{"nothing, but the receiver had more slots before", func(n *Network) {
			n.receive(start, mixerAddr, &heartbeat{id: mixerID, sequence: 2, slots: 2})
			n.hear(start, mixerID, 3, ms, 0)
		}, "", 2},
		{"listening", func(n *Network) { n.problem = errors.New("adapter gone") }, "Listening failed: adapter gone", 2},
		{"Dante", func(n *Network) { delete(n.devices, pcID) }, "No status messages from Dante", 1},
		{"messages from this PC", func(n *Network) { n.devices[pcID].heard = start.Add(-Gone) }, "No recent status messages", 2},
		{"this PC, for a while", func(n *Network) { n.devices[pcID].interrupted = true }, "interrupted", 2},
		{"messages from the receiver", func(n *Network) { n.devices[mixerID].heard = start.Add(-Gone) }, "count of late packets for pc to MIXER", 2},
		{"receiver, for a while", func(n *Network) { n.devices[mixerID].interrupted = true }, "count of late packets for pc to MIXER", 2},
		{"nothing, but the counter is rare", func(n *Network) { n.devices[mixerID].flows[0].lateAt = start.Add(-19 * time.Second) }, "", 2},
		{"counter", func(n *Network) { n.devices[mixerID].flows[0].lateAt = start.Add(-20 * time.Second) }, "count of late packets for pc to MIXER", 2},
		{"latency", func(n *Network) { n.devices[mixerID].flows[0].peak = 0 }, "No latency measured for pc to MIXER", 2},
		{"latency, but it was late", func(n *Network) { n.devices[pcID].flows = []flow{{newLate: 3, lateAt: start}} }, "No latency measured for MIXER to PC", 2},
		{"latency setting", func(n *Network) { n.devices[mixerID].setup.flows = []rxFlow{{1, 0, []int{1}}} }, "latency setting is unknown for pc to MIXER", 2},
		{"name of this PC", func(n *Network) { delete(n.announced, "pc") }, "Some flows", 1},
		{"subscriptions", func(n *Network) { n.devices[mixerID].setup = nil }, "Some flows", 1},
		{"flow of a subscription", func(n *Network) { n.devices[mixerID].setup.flows = nil }, "Some flows", 1},
		{"flow that was there before", func(n *Network) {
			n.devices[mixerID].setup.flows = nil
			n.Restart()
			n.hear(start, pcID, 2, ms, 0)
		}, "Some flows", 1},
		{"audio", func(n *Network) { n.devices[pcID].flows, n.devices[mixerID].flows = nil, nil }, "No flows found", 0},
		{"subscription to this PC", func(n *Network) { n.devices[mixerID].setup = &setup{senders: []string{"PLAYER"}} }, "", 1},
	} {
		n := testNetwork()
		n.announced["pc"] = &announcement{name: "PC", id: pcID}
		n.announced["mixer"] = &announcement{name: "MIXER", id: mixerID}
		n.hear(start, pcID, 1, ms, 0)
		n.hear(start, mixerID, 1, ms, 0)
		fromMixer, toMixer := *fromPC, *fromPC
		fromMixer.senders = []string{"MIXER"}
		n.devices[pcID].setup, n.devices[mixerID].setup = &fromMixer, &toMixer
		c.change(n)
		if s := n.snapshot(start); len(s.Flows) != c.own || (c.want == "") != (s.Missing == "") || !strings.Contains(s.Missing, c.want) {
			t.Errorf("%s: %+v", c.name, s)
		}
	}
}

func TestRestart(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	n.announced["pc"] = &announcement{name: "PC", id: pcID}
	n.hear(start, pcID, 1, 5*time.Millisecond, 100)
	now := start.Add(Gone)
	n.hear(now, pcID, 2, 2*time.Millisecond, 103)
	n.hear(now, pcID, 3, 2*time.Millisecond, 103) // back to normal, but the gap still counts
	if s := n.snapshot(now); !n.devices[pcID].interrupted || s.Flows[0].NewLate != 3 {
		t.Errorf("10 seconds of silence: %+v", s)
	}
	mixer := &device{interrupted: true, flows: []flow{{}, {peak: time.Millisecond, newLate: 2}}}
	n.devices[mixerID] = mixer
	n.Restart()
	if s := n.snapshot(now); len(s.Flows) != 1 || s.Flows[0].Peak != 0 || s.Flows[0].NewLate != 0 || n.devices[pcID].interrupted || mixer.flows[1] != (flow{}) || mixer.interrupted {
		t.Errorf("a new measurement: %+v", s)
	}
	n.hear(now.Add(time.Second), pcID, 4, time.Millisecond, 104)
	n.hear(now.Add(2*time.Second), pcID, 5, 0, 0) // the receiver restarted too
	if s := n.snapshot(now); s.Flows[0].Peak != time.Millisecond || s.Flows[0].NewLate != 1 || n.devices[pcID].interrupted {
		t.Errorf("after the restart: %+v", s)
	}
	n.receive(now.Add(10*time.Second), mixerAddr, &heartbeat{id: pcID, sequence: 6}) // no count for a while
	n.receive(now.Add(19*time.Second), mixerAddr, &heartbeat{id: pcID, sequence: 7})
	now = now.Add(22 * time.Second)
	if n.hear(now, pcID, 8, 0, 0); !n.devices[pcID].interrupted {
		t.Error("the missing count is forgotten")
	}
	n.Restart()
	n.hear(now, pcID, 9, time.Millisecond, 2)
	n.fail(errors.New("adapter gone"))
	if f := n.snapshot(now).Flows[0]; f.Peak != time.Millisecond || f.NewLate != 2 || f.Counted {
		t.Errorf("listening failed after a late packet: %+v", f)
	}
	n.problem = nil // listening works again
	if n.hear(now, pcID, 10, time.Millisecond, 2); !strings.Contains(n.snapshot(now).Missing, "interrupted") {
		t.Error("the failure is forgotten")
	}
	n.fail(errors.New("adapter gone"))
	n.Restart()
	if n.problem = nil; !n.devices[pcID].interrupted {
		t.Error("the new measurement started without listening")
	}
}

func TestFewMessages(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	n.announced["mixer"] = &announcement{name: "MIXER", id: mixerID}
	n.announced["pc"] = &announcement{name: "PC", id: pcID}
	want := func(step string, now time.Time, names ...string) {
		t.Helper()
		if s := n.snapshot(now); !slices.Equal(s.FewMessages, names) {
			t.Errorf("%s: %q", step, s.FewMessages)
		}
	}
	want("only over mDNS", start, "MIXER")
	n.hear(start, mixerID, 1, 0, 0)
	want("one message", start, "MIXER")
	n.hear(start, mixerID, 2, 0, 0)
	want("two messages", start)
	want("silent", start.Add(Gone), "MIXER")
}

func TestDeviceOutsideSubnet(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	n.adapter.Subnet = netip.MustParsePrefix("198.51.100.0/24")
	n.hear(start, mixerID, 1, 0, 0)
	n.hear(start, mixerID, 4, 0, 0) // two are missing
	if s := n.snapshot(start); len(s.Devices) != 1 || !s.Devices[0].Outside || s.Devices[0].Received != 50 {
		t.Errorf("%+v", s.Devices)
	}
}

// Strange messages cannot fill the memory, and cannot take the place of this PC.
func TestDevicesAreLimited(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	for i := range maxDevices + 10 {
		n.hear(start, fmt.Sprint(i), 1, 0, 0)
	}
	n.hear(start, pcID, 1, 0, 0)
	if len(n.devices) != maxDevices+1 || n.devices[pcID] == nil {
		t.Errorf("%d devices", len(n.devices))
	}
}

func TestAdapterAddress(t *testing.T) {
	t.Parallel()
	all, err := Adapters()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if !a.IP.Is4() || !a.Subnet.Contains(a.IP) || a.IP.IsLoopback() {
			t.Errorf("%+v", a)
		}
	}
	if _, err := FindAdapter("does not exist"); err == nil {
		t.Error("an unknown adapter was found")
	}
}
