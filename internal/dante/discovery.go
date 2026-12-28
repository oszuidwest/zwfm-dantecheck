package dante

import (
	"context"
	"errors"
	"maps"
	"net"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

// The two mDNS services that tell how to read a device.
const (
	serviceARC = "_netaudio-arc._udp.local." // the port and protocol version for read requests
	serviceCMC = "_netaudio-cmc._udp.local." // the ID in the heartbeats
)

// announcement is what a device says about itself over mDNS.
type announcement struct {
	name, id string
	port     uint16
	version  string
}

// discover asks which devices there are: a few times at first, then every minute.
func (n *Network) discover(ctx context.Context) {
	for wait := time.Second; ctx.Err() == nil; wait = min(2*wait, time.Minute) {
		if err := n.ask(ctx, min(wait, 3*time.Second)); err != nil {
			wait = time.Second // the adapter may be back soon
		}
		sleep(ctx, wait)
	}
}

// ask sends the question from a free port, so devices answer directly to that port. The mDNS
// port itself stays untouched, because Dante Virtual Soundcard needs it.
func (n *Network) ask(ctx context.Context, wait time.Duration) error {
	adapter := n.currentAdapter()
	conn, err := listenUDP(ctx, net.ListenConfig{}, adapter.IP, 0)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	p := ipv4.NewPacketConn(conn)
	// Loopback is for Dante on this PC.
	if err := errors.Join(p.SetMulticastInterface(&adapter.Interface), p.SetMulticastTTL(255), p.SetMulticastLoopback(true),
		conn.SetReadDeadline(time.Now().Add(wait))); err != nil {
		return err
	}
	if err := send(conn, n.groups.MDNS, question()); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	buf := make([]byte, maxDatagram)
	for {
		size, _, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return nil // the time is up
		}
		n.announce(buf[:size])
	}
}

func question() []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{})
	_ = b.StartQuestions()
	for _, service := range []string{serviceARC, serviceCMC} {
		_ = b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(service), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET})
	}
	packet, _ := b.Finish() // fixed names, so this cannot fail
	return packet
}

// announce remembers what devices say in an mDNS answer.
func (n *Network) announce(answer []byte) {
	var m dnsmessage.Message
	if m.Unpack(answer) != nil || !m.Response {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, r := range append(m.Answers, m.Additionals...) {
		name, service, _ := strings.Cut(r.Header.Name.String(), ".")
		if service != serviceARC && service != serviceCMC {
			continue
		}
		key := strings.ToLower(name)
		a := n.announced[key]
		if a == nil {
			if len(n.announced) >= maxDevices {
				continue
			}
			a = &announcement{name: printable(name)}
			n.announced[key] = a
		}
		switch body := r.Body.(type) {
		case *dnsmessage.SRVResource:
			if service == serviceARC {
				a.port = body.Port
			}
		case *dnsmessage.TXTResource:
			for _, t := range body.TXT {
				if version, ok := strings.CutPrefix(t, "arcp_vers="); ok {
					a.version = version
				} else if id, ok := strings.CutPrefix(t, "id="); ok && service == serviceCMC {
					a.id = strings.ToLower(id)
					// A device that was renamed loses its old name.
					maps.DeleteFunc(n.announced, func(_ string, old *announcement) bool { return old != a && old.id == a.id })
				}
			}
		}
	}
}
