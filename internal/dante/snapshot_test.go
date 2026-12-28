package dante

import (
	"fmt"
	"net/netip"
	"slices"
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

func look(t *testing.T, n *Network, now time.Time) Snapshot {
	t.Helper()
	s, err := n.snapshot(now)
	if err != nil {
		t.Fatal(err)
	}
	return s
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
		s := look(t, n, now)
		if f := s.Flows[0]; f.Latency != c.latency || f.Late != c.late || !f.Counted || f.NewLate != c.newLate || f.Peak != c.peak {
			t.Errorf("step %d: %+v", i, f)
		}
	}
	now := start.Add(5*time.Hour + 12*time.Second)
	if s := look(t, n, now); s.Up || s.Flows[0].Latency != 0 || s.Flows[0].Counted || s.Flows[0].PeakAt != start.Add(time.Second) {
		t.Errorf("after 11 seconds of silence: %+v", s)
	}
	n.receive(now, mixerAddr, &heartbeat{id: pcID, sequence: 4})
	if s := look(t, n, now); !s.Up || !s.Flows[0].Counted {
		t.Errorf("11 seconds without a counter: %+v", s)
	}
	now = now.Add(10 * time.Second)
	n.receive(now, mixerAddr, &heartbeat{id: pcID, sequence: 5})
	if s := look(t, n, now); s.Flows[0].Counted {
		t.Errorf("21 seconds without a counter: %+v", s)
	}
}

// If the subscriptions of a receiver are not known, a flow may come from this PC.
func TestComplete(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	n.announced["pc"] = &announcement{name: "PC", id: pcID}
	n.hear(start, pcID, 1, time.Millisecond, 0)
	n.hear(start, mixerID, 1, time.Millisecond, 0)
	for _, c := range []struct {
		name  string
		setup *setup
		want  bool
		own   int
	}{
		{"not read", nil, false, 1},
		{"subscribed to this PC, flow unknown", &setup{senders: []string{"pc"}}, false, 1},
		{"not subscribed to this PC", &setup{senders: []string{"PLAYER"}}, true, 1},
		{"flow from this PC", &setup{senders: []string{"pc"}, slots: 1, flows: []rxFlow{{1, 1, []int{1}}}}, true, 2},
	} {
		n.devices[mixerID].setup = c.setup
		if s := look(t, n, start); s.Complete != c.want || len(s.Flows) != c.own {
			t.Errorf("%s: %+v", c.name, s)
		}
	}
}

func TestFewMessages(t *testing.T) {
	t.Parallel()
	n := testNetwork()
	n.announced["mixer"] = &announcement{name: "MIXER", id: mixerID}
	n.announced["pc"] = &announcement{name: "PC", id: pcID}
	want := func(step string, now time.Time, names ...string) {
		t.Helper()
		if s := look(t, n, now); !slices.Equal(s.FewMessages, names) {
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
	if s := look(t, n, start); len(s.Devices) != 1 || !s.Devices[0].Outside || s.Devices[0].Received != 50 {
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
