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
	Peak             time.Duration // highest since Restart
	PeakAt           time.Time
	Limit            time.Duration // the latency setting; 0 is unknown
	Late             uint32        // late packets, counted by the receiver
	NewLate          uint32        // the same, since Restart
	Counted          bool          // the counts are recent, without interruptions
}

// Name tells flows apart: two devices often share more than one.
func (f Flow) Name() string {
	return fmt.Sprintf("%s to %s, flow %d", f.Sender, f.Receiver, f.Number)
}

// Used returns how much of the latency setting was used, in percent.
func (f Flow) Used() float64 {
	if f.Limit <= 0 {
		return 0
	}
	return 100 * float64(f.Peak) / float64(f.Limit)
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
	Problem     error     // why listening fails
	Heard       time.Time // last message from Dante on this PC; zero without Dante
	Up          bool      // that was recent
	Flows       []Flow    // to or from this PC
	Missing     string    // why Flows does not tell everything; empty if it does
	Others      []Flow    // all other flows
	Devices     []Device
	FewMessages []string // devices that we know by name but hardly hear
}

// Snapshot returns the current state. What was measured stays, also if listening fails now.
func (n *Network) Snapshot() Snapshot { return n.snapshot(time.Now()) }

func (n *Network) snapshot(now time.Time) Snapshot {
	n.mu.Lock()
	defer n.mu.Unlock()
	var s Snapshot
	if n.problem != nil {
		s.Problem = fmt.Errorf("cannot listen: %w", n.problem)
	}
	names := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(n.announced)) {
		a := n.announced[name]
		names[a.id] = a.name
		if a.id != "" && a.id != n.id && n.devices[a.id] == nil {
			s.FewMessages = append(s.FewMessages, a.name)
		}
	}
	own, hidden := names[n.id], false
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
			case d.flows[slot].latencyAt.IsZero() && f.Late == 0: // a slot that was never used
			case id == n.id || own != "" && strings.EqualFold(f.Sender, own):
				s.Flows = append(s.Flows, f)
			default:
				s.Others = append(s.Others, f)
				hidden = hidden || d.mayHide(f, own)
			}
		}
	}
	if d := n.devices[n.id]; d != nil {
		s.Heard, s.Up = d.heard, n.problem == nil && now.Sub(d.heard) < Gone
	}
	s.Missing = n.missing(s, own == "" || hidden)
	return s
}

// missing explains why the measurement of the flows is not complete.
func (n *Network) missing(s Snapshot, hidden bool) string {
	switch {
	case s.Problem != nil:
		return "Cannot listen: " + n.problem.Error()
	case s.Heard.IsZero():
		return "No Dante status messages heard from this PC"
	case !s.Up:
		return "No recent Dante status messages heard from this PC"
	case len(s.Flows) == 0:
		return "No audio flows detected for this PC"
	case n.devices[n.id].interrupted:
		return "No status messages heard from this PC for a while"
	case hidden:
		return "Some flows from this PC may be missing"
	}
	for _, f := range s.Flows {
		switch {
		case !f.Counted:
			return "No complete count of late packets for " + f.Name()
		case f.Peak == 0:
			return "No latency measured for " + f.Name()
		case f.Limit == 0:
			return "The latency setting could not be read for " + f.Name()
		}
	}
	return ""
}

func (d *device) snapshotFlow(now time.Time, id, name string, slot int) Flow {
	const latencyStale, lateStale = 10 * time.Second, 20 * time.Second // some devices send the counters less often
	f := d.flows[slot]
	out := Flow{
		Key: fmt.Sprintf("%s %d", id, slot), Number: slot + 1, Receiver: name, Sender: UnknownSender,
		Peak: f.peak, PeakAt: f.peakAt, Late: f.late, NewLate: f.newLate,
		Counted: !d.interrupted && now.Sub(d.heard) < Gone && now.Sub(f.lateAt) < lateStale,
	}
	if now.Sub(f.latencyAt) < latencyStale {
		out.Latency = f.latency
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
