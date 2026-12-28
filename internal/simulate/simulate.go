// Package simulate imitates three Dante devices on the loopback adapter. Only tests use it.
package simulate

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

type device struct {
	name    string
	id      [8]byte
	version string
	slots   int
	senders []string // per receive channel; empty without a subscription
	flows   []flow   // in the first slots
	port    uint16   // for read requests
}

type flow struct {
	samples, late uint32
	rise          uint32 // new late packets per heartbeat
	limit         time.Duration
	channels      []int
}

func devices() []*device {
	const ms = time.Millisecond
	return []*device{
		{
			name: "MIXER", id: [8]byte{2, 0, 0, 0xff, 0xfe, 0, 0, 1}, version: "2.8.9", slots: 32,
			senders: slices.Concat([]string{"PLAYER", "PLAYER", "STUDIO-PC", "STUDIO-PC"}, make([]string, 16)),
			flows:   []flow{{90, 120, 1, 10 * ms, []int{1, 2}}, {82, 12, 0, 10 * ms, []int{3, 4}}},
		},
		{name: "PLAYER", id: [8]byte{2, 0, 0, 0xff, 0xfe, 0, 0, 2}, version: "2.8.15", slots: 16, senders: make([]string, 2)},
		{
			name: "STUDIO-PC", id: [8]byte{2, 0, 0, 0xff, 0xfe, 0, 0, 3}, version: "2.8.15", slots: 16,
			senders: []string{"MIXER", "PLAYER"},
			flows:   []flow{{34, 7, 0, 4 * ms, []int{1}}, {82, 0, 0, 4 * ms, []int{2}}},
		},
	}
}

// Start runs the devices until the test ends. It returns the adapter as it would be on STUDIO-PC,
// and the groups to use. Every test gets its own ports, so tests can run at the same time.
func Start(t *testing.T) (dante.Adapter, dante.Groups) {
	t.Helper()
	adapter := Loopback(t)
	adapter.HardwareAddr = net.HardwareAddr{2, 0, 0, 0, 0, 3}
	groups := dante.StandardGroups()
	groups.Heartbeat = netip.AddrPortFrom(groups.Heartbeat.Addr(), freePort(t))
	groups.MDNS = netip.AddrPortFrom(groups.MDNS.Addr(), freePort(t))

	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	all := devices()
	var announcements [][]byte
	for _, d := range all {
		conn := listen(t)
		d.port = conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
		announcements = append(announcements, d.announcement())
		wg.Go(func() {
			serve(t.Context(), conn, func(request []byte) [][]byte { return [][]byte{d.reply(t, request)} })
		})
	}
	questions, err := net.ListenMulticastUDP("udp4", &adapter.Interface, net.UDPAddrFromAddrPort(groups.MDNS))
	if err != nil {
		t.Fatal(err)
	}
	out := listen(t)
	p := ipv4.NewPacketConn(out)
	err = errors.Join(ipv4.NewPacketConn(questions).SetMulticastLoopback(true), p.SetMulticastInterface(&adapter.Interface), p.SetMulticastLoopback(true))
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { serve(t.Context(), questions, func([]byte) [][]byte { return announcements }) })
	wg.Go(func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for number := 1; ; number++ {
			for _, d := range all {
				// Windows refuses this as long as nobody listens. A real device does not care either.
				_, _ = out.WriteToUDPAddrPort(d.heartbeat(number), groups.Heartbeat)
			}
			select {
			case <-t.Context().Done():
				return
			case <-tick.C:
			}
		}
	})
	return adapter, groups
}

// Loopback returns the loopback adapter of this system.
func Loopback(t *testing.T) dante.Adapter {
	t.Helper()
	all, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(ifi net.Interface) bool { return ifi.Flags&net.FlagLoopback != 0 })
	if i < 0 {
		t.Fatal("no loopback adapter")
	}
	adapter, err := dante.FindAdapter(all[i].Name)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	conn := listen(t)
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
}

func listen(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// serve answers every message until ctx stops.
func serve(ctx context.Context, conn *net.UDPConn, answer func(request []byte) [][]byte) {
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	buf := make([]byte, 2048)
	for ctx.Err() == nil {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			continue // on Windows also after an answer to a closed port
		}
		for _, reply := range answer(buf[:n]) {
			_, _ = conn.WriteToUDPAddrPort(reply, from)
		}
	}
}

func put16(b []byte, at, value int) { binary.BigEndian.PutUint16(b[at:], uint16(value)) }

func (d *device) heartbeat(number int) []byte {
	latency, late := make([]byte, 24+4*d.slots), make([]byte, 20+4*d.slots)
	put16(latency, 2, 0x8003)
	put16(late, 2, 0x8004)
	put16(latency, 22, 48000)
	for i, f := range d.flows {
		binary.BigEndian.PutUint32(latency[24+4*i:], f.samples)
		binary.BigEndian.PutUint32(late[20+4*i:], f.late+f.rise*uint32(number))
	}
	b := make([]byte, 32)
	copy(b[8:], d.id[:])
	copy(b[16:], "Audinate")
	for _, record := range [][]byte{latency, late} {
		put16(record, 0, len(record))
		put16(record, 4, 4)
		put16(record, 12, d.slots)
		put16(record, 16, len(record)-4*d.slots)
		b = append(b, record...)
	}
	put16(b, 0, 0xFFFE)
	put16(b, 2, len(b))
	put16(b, 4, number)
	return b
}

func (d *device) announcement() []byte {
	answer := func(service string, body dnsmessage.ResourceBody) dnsmessage.Resource {
		return dnsmessage.Resource{Header: dnsmessage.ResourceHeader{
			Name: dnsmessage.MustNewName(d.name + "." + service + "._udp.local."), Class: dnsmessage.ClassINET, TTL: 4500,
		}, Body: body}
	}
	packet, err := (&dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Answers: []dnsmessage.Resource{
		answer("_netaudio-arc", &dnsmessage.SRVResource{Port: d.port, Target: dnsmessage.MustNewName(d.name + ".local.")}),
		answer("_netaudio-arc", &dnsmessage.TXTResource{TXT: []string{"arcp_vers=" + d.version, "arcp_min=0.2.4"}}),
		answer("_netaudio-cmc", &dnsmessage.SRVResource{Port: 8800, Target: dnsmessage.MustNewName(d.name + ".local.")}),
		answer("_netaudio-cmc", &dnsmessage.TXTResource{TXT: []string{"id=" + hex.EncodeToString(d.id[:]), "process=0"}}),
	}}).Pack()
	if err != nil {
		panic(err)
	}
	return packet
}

// reply answers a read request. Any other request fails the test.
func (d *device) reply(t *testing.T, request []byte) []byte {
	b := make([]byte, 50, 1500)
	copy(b, request[:8])
	put16(b, 8, 1) // success
	is280F := request[1] == 0x0F
	switch opcode := binary.BigEndian.Uint16(request[6:]); opcode {
	case 0x1000:
		put16(b, 14, len(d.senders))
		put16(b, 24, d.slots)
	case 0x3400:
		b = d.channelPage(b, int(binary.BigEndian.Uint16(request[20:])), is280F)
	case 0x3600:
		b = d.flowPage(b, is280F)
	default:
		t.Errorf("%s got a request with opcode %04x", d.name, opcode)
	}
	put16(b, 2, len(b))
	return b
}

// channelPage adds the receive channels from first, at most 16 per page.
func (d *device) channelPage(b []byte, first int, is280F bool) []byte {
	kind, size, source := 0x141C, 56, 46
	if is280F {
		kind, size, source = 0x161E, 60, 50
	}
	page := d.senders[first-1:]
	if len(page) > 16 {
		page = page[:16]
		put16(b, 8, 0x8112) // more pages
	}
	b[17] = byte(len(page))
	for i, sender := range page {
		at := len(b)
		b = append(b, make([]byte, size)...)
		put16(b, 18+2*i, at)
		put16(b, at, kind)
		put16(b, at+2, first+i)
		put16(b, at+6, 3) // audio
		if sender != "" {
			put16(b, at+source, len(b))
			b = append(append(b, sender...), 0)
		}
	}
	return b
}

func (d *device) flowPage(b []byte, is280F bool) []byte {
	kind, size, chain := 0x1422, 84, 52
	if is280F {
		kind, size, chain = 0x1626, 92, 56
	}
	b[17] = byte(len(d.flows))
	for i, f := range d.flows {
		at := len(b)
		b = append(b, make([]byte, size)...)
		put16(b, 18+2*i, at)
		put16(b, at, kind)
		put16(b, at+6, 3) // audio
		put16(b, at+8, i+1)
		binary.BigEndian.PutUint32(b[at+24:], uint32(f.limit))
		put16(b, at+chain, len(f.channels))
		put16(b, at+chain+2, len(b))
		for j, channel := range f.channels { // a link per channel
			link := make([]byte, 8)
			put16(link, 0, channel)
			put16(link, 2, 2)
			link[6] = byte(j + 1)
			if j < len(f.channels)-1 {
				put16(link, 4, len(b)+8)
			}
			b = append(b, link...)
		}
	}
	return b
}
