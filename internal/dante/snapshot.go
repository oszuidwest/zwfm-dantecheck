package dante

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// UnknownSender is the sender of a flow whose receiver could not be read.
const UnknownSender = "unknown"

// Flow is an audio flow, as measured by its receiver.
type Flow struct {
	Key              string // stays the same, also when a name changes
	Number           int    // at the receiver, from 1
	Receiver, Sender string
	Latency          time.Duration // last measurement
	LatencyAt        time.Time
	Peak             time.Duration // highest since we listen
	PeakAt           time.Time
	Limit            time.Duration // the latency setting; 0 is unknown
	Late             uint32        // late packets, counted by the receiver
	Counted          bool          // Late is recent
	NewLate          uint32        // late packets since we listen
}

// Name tells flows apart: two devices often share more than one.
func (f Flow) Name() string {
	return fmt.Sprintf("%s to %s, flow %d", f.Sender, f.Receiver, f.Number)
}

// Device is another Dante device that this PC can hear.
type Device struct {
	ID, Name, Address string
	Heard             time.Time
	Silent            bool    // that was too long ago
	Outside           bool    // not in the subnet of our adapter
	Received          float64 // percentage of its messages that arrived
}

// Snapshot is what we know at one moment.
type Snapshot struct {
	Heard       time.Time // last message from Dante on this PC; zero without Dante
	Up          bool      // that was recent
	Complete    bool      // all flows from this PC are recognized
	Flows       []Flow    // to or from this PC
	Others      []Flow    // all other flows
	Devices     []Device
	FewMessages []string // devices that we know by name but hardly hear
}

// Snapshot returns the current state, or why listening fails.
func (n *Network) Snapshot() (Snapshot, error) { return n.snapshot(time.Now()) }

func (n *Network) snapshot(now time.Time) (Snapshot, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.problem != nil {
		return Snapshot{}, fmt.Errorf("cannot listen: %w", n.problem)
	}
	var s Snapshot
	names := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(n.announced)) {
		a := n.announced[name]
		names[a.id] = a.name
		if a.id != "" && a.id != n.id && n.devices[a.id] == nil {
			s.FewMessages = append(s.FewMessages, a.name)
		}
	}
	own := names[n.id]
	if d := n.devices[n.id]; d != nil {
		s.Heard, s.Up, s.Complete = d.heard, now.Sub(d.heard) < Gone, own != ""
	}
	label := func(id string) string { return cmp.Or(names[id], id) }
	ids := slices.SortedFunc(maps.Keys(n.devices), func(a, b string) int {
		return cmp.Or(cmp.Compare(label(a), label(b)), cmp.Compare(a, b))
	})
	for _, id := range ids {
		d := n.devices[id]
		if id != n.id {
			o := Device{
				ID: id, Name: label(id), Address: d.addr.String(), Heard: d.heard, Silent: now.Sub(d.heard) >= Gone,
				Outside: !n.adapter.Subnet.Contains(d.addr), Received: 100 * float64(d.received) / float64(d.received+d.missed),
			}
			s.Devices = append(s.Devices, o)
			if d.received < 2 || o.Silent {
				s.FewMessages = append(s.FewMessages, o.Name)
			}
		}
		for _, slot := range slices.Sorted(maps.Keys(d.flows)) {
			f := d.snapshotFlow(now, id, label(id), slot)
			switch {
			case f.Peak == 0 && f.Late == 0 && f.NewLate == 0: // a slot that was never used
			case id == n.id || own != "" && strings.EqualFold(f.Sender, own):
				s.Flows = append(s.Flows, f)
			default:
				s.Others = append(s.Others, f)
				s.Complete = s.Complete && !d.mayHide(f, own)
			}
		}
	}
	return s, nil
}

func (d *device) snapshotFlow(now time.Time, id, name string, slot int) Flow {
	const latencyStale, lateStale = 10 * time.Second, 20 * time.Second // some devices send the counters less often
	f := d.flows[slot]
	out := Flow{
		Key: fmt.Sprintf("%s %d", id, slot), Number: slot + 1, Receiver: name, Sender: UnknownSender,
		Peak: f.peak, PeakAt: f.peakAt, Late: f.late, Counted: now.Sub(d.heard) < Gone && now.Sub(f.lateAt) < lateStale, NewLate: f.newLate,
	}
	if now.Sub(f.latencyAt) < latencyStale {
		out.Latency, out.LatencyAt = f.latency, f.latencyAt
	}
	if d.setup != nil {
		sender, limit := d.setup.source(slot, d.slots)
		out.Sender, out.Limit = cmp.Or(sender, UnknownSender), limit
	}
	return out
}

// mayHide is true if a flow without a known sender may come from the device with this name.
func (d *device) mayHide(f Flow, name string) bool {
	return f.Sender == UnknownSender && (f.Peak > 0 || f.NewLate > 0) &&
		(d.setup == nil || slices.ContainsFunc(d.setup.senders, func(s string) bool { return strings.EqualFold(s, name) }))
}
