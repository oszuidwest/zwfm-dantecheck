// Package dante listens to the status messages of Dante devices and reads how their audio flows
// are set up. It never changes anything, and it never receives audio.
package dante

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/net/ipv4"
)

const (
	// Gone is how long a device can be silent before it counts as gone.
	Gone = 10 * time.Second

	readEvery   = 10 * time.Second // per device
	retryAfter  = 5 * time.Second
	checkEvery  = 5 * time.Second
	lateStale   = 20 * time.Second // some devices send the count of late packets less often
	maxSilence  = time.Minute      // then join the group again: a switch may have stopped sending
	maxDatagram = 65535
	maxDevices  = 200 // strange messages must not fill the memory
)

// Groups are the two multicast groups in use. Neither of them carries audio.
type Groups struct{ Heartbeat, MDNS netip.AddrPort }

// StandardGroups returns the groups that Dante devices use.
func StandardGroups() Groups {
	return Groups{
		Heartbeat: netip.MustParseAddrPort("224.0.0.233:8708"),
		MDNS:      netip.AddrPortFrom(mdnsGroup, 5353),
	}
}

// Network keeps track of all Dante devices that this PC can hear. It only opens the port for
// heartbeats. On a PC with Dante Virtual Soundcard, opening the ports for the clock or for mDNS
// could make it miss messages.
type Network struct {
	id     string // of Dante on this PC
	groups Groups

	mu        sync.Mutex
	adapter   Adapter
	problem   error // why listening fails
	devices   map[string]*device
	announced map[string]*announcement // by name in lower case
}

type device struct {
	addr             netip.Addr
	heard            time.Time // last heartbeat
	last             uint16    // its number
	interrupted      bool      // something was gone for too long since the last Restart
	received, missed int
	flows            []flow    // by slot, also the ones it no longer has
	slots            int       // how many it has now
	setup            *setup    // nil until it is read
	asked            time.Time // start of the last read
}

type flow struct {
	latency, peak     time.Duration
	latencyAt, peakAt time.Time
	late, newLate     uint32
	lateAt            time.Time
}

// NewNetwork prepares to listen on this adapter.
func NewNetwork(a Adapter, groups Groups) (*Network, error) {
	mac := []byte(a.HardwareAddr)
	if len(mac) != 6 {
		return nil, errors.New("this adapter has no standard MAC address")
	}
	id := fmt.Sprintf("%xfffe%x", mac[:3], mac[3:])
	return &Network{id: id, groups: groups, adapter: a, devices: map[string]*device{}, announced: map[string]*announcement{}}, nil
}

// Start listens until ctx stops, or until the caller calls stop, which waits for the end.
func (n *Network) Start(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { n.discover(ctx) })
	wg.Go(func() {
		for Sleep(ctx, time.Second) {
			n.readDevices(ctx)
		}
	})
	wg.Go(func() {
		for ctx.Err() == nil {
			if err := n.listen(ctx); err != nil && ctx.Err() == nil {
				n.fail(err)
				Sleep(ctx, retryAfter)
			}
		}
	})
	return func() { cancel(); wg.Wait() }
}

// Restart begins a new measurement. What we know about the devices stays.
func (n *Network) Restart() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, d := range n.devices {
		d.interrupted = n.problem != nil
		for i := range d.flows {
			d.flows[i].peak, d.flows[i].newLate = 0, 0
		}
	}
}

func (n *Network) fail(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.problem = err
	for _, d := range n.devices {
		d.interrupted = true
	}
}

func (n *Network) currentAdapter() Adapter {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.adapter
}

// listen receives heartbeats until something goes wrong or there is a long silence.
func (n *Network) listen(ctx context.Context) error {
	adapter, err := FindAdapter(n.currentAdapter().Name)
	if err != nil {
		return err
	}
	group := n.groups.Heartbeat
	conn, err := listenUDP(ctx, net.ListenConfig{Control: reuseAddr}, bindAddr(adapter.IP, group.Addr()), group.Port())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	if err := ipv4.NewPacketConn(conn).JoinGroup(&adapter.Interface, net.UDPAddrFromAddrPort(group)); err != nil {
		return fmt.Errorf("cannot join multicast group %s: %w", group.Addr(), err)
	}
	_ = conn.SetReadBuffer(1 << 20)
	n.mu.Lock()
	n.adapter, n.problem = adapter, nil
	n.mu.Unlock()

	buf := make([]byte, maxDatagram)
	heard, checked := time.Now(), time.Now()
	for time.Since(heard) < maxSilence {
		if time.Since(checked) >= checkEvery {
			if now, err := FindAdapter(adapter.Name); err != nil || now.Index != adapter.Index || now.IP != adapter.IP {
				return errors.New("the network adapter is gone or has changed")
			}
			checked = time.Now()
		}
		if err := conn.SetReadDeadline(checked.Add(checkEvery)); err != nil {
			return err
		}
		size, from, err := conn.ReadFromUDPAddrPort(buf)
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			continue
		}
		if err != nil {
			return err
		}
		heard = time.Now()
		if h, err := parseHeartbeat(buf[:size]); err == nil {
			n.receive(heard, from.Addr().Unmap(), h)
		}
	}
	return nil
}

func listenUDP(ctx context.Context, lc net.ListenConfig, ip netip.Addr, port uint16) (*net.UDPConn, error) {
	conn, err := lc.ListenPacket(ctx, "udp4", netip.AddrPortFrom(ip, port).String())
	if err != nil {
		return nil, err
	}
	return conn.(*net.UDPConn), nil
}

// receive processes a heartbeat.
func (n *Network) receive(now time.Time, from netip.Addr, h *heartbeat) {
	n.mu.Lock()
	defer n.mu.Unlock()
	d := n.devices[h.id]
	if d == nil {
		if len(n.devices) >= maxDevices && h.id != n.id {
			return
		}
		d = &device{}
		n.devices[h.id] = d
	}
	missed, fresh := d.next(h.sequence, now)
	if !fresh {
		return
	}
	d.addr = from
	d.received++
	d.missed += missed
	if h.slots > 0 {
		d.slots = h.slots
		d.flows = append(d.flows, make([]flow, max(0, d.slots-len(d.flows)))...)
	}
	for slot, latency := range h.latency {
		f := &d.flows[slot]
		f.latency, f.latencyAt = latency, now
		if latency > f.peak {
			f.peak, f.peakAt = latency, now
		}
	}
	for slot, late := range h.late {
		f := &d.flows[slot]
		d.interrupted = d.interrupted || !f.lateAt.IsZero() && now.Sub(f.lateAt) >= lateStale
		switch {
		case f.lateAt.IsZero(): // the first count is where we start
		case late < f.late: // the receiver restarted and counts from zero
			f.newLate += late
		default:
			f.newLate += late - f.late
		}
		f.late, f.lateAt = late, now
	}
}

// readDevices reads the setup of every device that is due, all at the same time.
func (n *Network) readDevices(ctx context.Context) {
	var wg sync.WaitGroup
	n.mu.Lock()
	now, from := time.Now(), n.adapter
	for _, a := range n.announced {
		d := n.devices[a.id]
		// Requests stay within the subnet of the adapter, and a silent device does not answer.
		if d == nil || a.port == 0 || !from.Subnet.Contains(d.addr) || now.Sub(d.heard) >= Gone || now.Sub(d.asked) < readEvery {
			continue
		}
		d.asked = now
		to, version := netip.AddrPortFrom(d.addr, a.port), a.version
		wg.Go(func() {
			s, err := readSetup(ctx, from.IP, to, version)
			n.mu.Lock()
			defer n.mu.Unlock()
			if err == nil || d.setup == nil { // a busy PC can miss an answer
				d.setup = s
			}
		})
	}
	n.mu.Unlock()
	wg.Wait()
}

// Sleep waits, and reports whether the time passed before ctx stopped.
func Sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
