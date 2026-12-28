package dante

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	resultSuccess   = 0x0001
	resultMorePages = 0x8112

	mediaAudio = 3
)

var errMalformed = errors.New("unreadable answer")

// setup is what a device says about the audio it receives.
type setup struct {
	senders []string // sending device per receive channel; empty without a subscription
	flows   []rxFlow
	slots   int // the number of flows it can receive
}

// rxFlow is a received flow in the setup of a device.
type rxFlow struct {
	number   int
	limit    time.Duration // the latency setting
	channels []int         // receive channels fed by this flow, from 1
}

// source returns the sender and the latency setting of a slot in the heartbeat. Slots are in
// order of flow number, but only if the heartbeat has as many slots as the device has flows.
// If anything does not add up, it does not guess: empty and 0 mean unknown.
func (s *setup) source(slot, slots int) (sender string, limit time.Duration) {
	i := slices.IndexFunc(s.flows, func(f rxFlow) bool { return f.number == slot+1 })
	if i < 0 || slots != s.slots {
		return "", 0
	}
	f := s.flows[i]
	for _, channel := range f.channels {
		if channel > len(s.senders) || s.senders[channel-1] == "" || sender != "" && s.senders[channel-1] != sender {
			return "", f.limit
		}
		sender = s.senders[channel-1]
	}
	return sender, f.limit
}

// readSetup reads the subscriptions and flows of a device, one request at a time. version is
// the protocol version that the device announced. If only the flows cannot be read, the rest
// still comes along with the error.
func readSetup(ctx context.Context, from netip.Addr, to netip.AddrPort, version string) (*setup, error) {
	protocol, err := protocolFor(version)
	if err != nil {
		return nil, err
	}
	conn, err := listenUDP(ctx, net.ListenConfig{}, from, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := &client{conn: conn, to: to, protocol: protocol}
	r, _, err := c.ask(ctx, opChannelCount)
	if err != nil {
		return nil, fmt.Errorf("read the number of channels: %w", err)
	}
	channels, slots := r.u16(14), r.u16(24)
	if r.bad || channels > maxCount || slots > maxCount {
		return nil, fmt.Errorf("read the number of channels: %w", errMalformed)
	}
	s := &setup{slots: slots}
	err = c.pages(ctx, opRxChannelStatus, channels, func(r *reader, at, texts int) int {
		s.senders = append(s.senders, rxSender(r, at, texts))
		return r.u16(at + 2)
	})
	if err == nil && len(s.senders) != channels {
		err = errMalformed
	}
	if err != nil {
		return nil, fmt.Errorf("read the receive channels: %w", err)
	}
	err = c.pages(ctx, opRxFlowStatus, slots, func(r *reader, at, _ int) int {
		s.flows = append(s.flows, readFlow(r, at))
		return r.u16(at + 8)
	})
	if err != nil {
		s.flows = nil
		return s, fmt.Errorf("read the flows: %w", err)
	}
	return s, nil
}

// protocolFor translates the announced version, such as "2.8.9", to the newest one we know.
func protocolFor(version string) (uint16, error) {
	v := make([]int, 3)
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &v[0], &v[1], &v[2]); err == nil {
		switch {
		case slices.Compare(v, []int{2, 8, 15}) >= 0:
			return protocol280F, nil
		case slices.Compare(v, []int{2, 8, 9}) >= 0:
			return protocol2809, nil
		}
	}
	return 0, fmt.Errorf("unknown protocol version %q", version)
}

// client sends read requests to one device.
type client struct {
	conn     *net.UDPConn
	to       netip.AddrPort
	protocol uint16
	id       uint16
}

// pages asks for all records and calls parse with the place of each one, and with the first
// place where texts can be. parse returns the number of the record. Numbers must go up and stay
// within limit, so it always ends, whatever a device answers.
func (c *client) pages(ctx context.Context, opcode uint16, limit int, parse func(r *reader, at, texts int) int) error {
	const table = 18
	last, media := 0, uint16(1)
	for {
		body := make([]byte, 24)
		binary.BigEndian.PutUint16(body[6:], 1)
		binary.BigEndian.PutUint16(body[8:], media)
		binary.BigEndian.PutUint16(body[10:], uint16(last+1))
		r, more, err := c.ask(ctx, opcode, body...)
		if err != nil {
			return err
		}
		count := r.u8(headerSize + 7)
		texts := table + 2*count
		for i := range count {
			at := r.u16(table + 2*i)
			number := parse(r, at, texts)
			if r.bad || at < texts || r.u16(at+6) != mediaAudio || number <= last || number > limit {
				return errMalformed
			}
			last = number
		}
		if !more {
			return nil
		}
		if count == 0 {
			return errMalformed
		}
		if opcode == opRxChannelStatus {
			media = mediaAudio // this is how Dante Controller asks for the next page
		}
	}
}

// ask sends one request and waits for the answer with the same ID.
func (c *client) ask(ctx context.Context, opcode uint16, body ...byte) (r *reader, more bool, err error) {
	const attempts, timeout = 2, time.Second
	c.id++
	packet := request(c.protocol, opcode, c.id, body...)
	buf := make([]byte, maxDatagram)
	for range attempts {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if err := send(c.conn, c.to, packet); err != nil {
			return nil, false, err
		}
		deadline := time.Now().Add(timeout)
		if err := c.conn.SetReadDeadline(deadline); err != nil {
			return nil, false, err
		}
		for time.Now().Before(deadline) {
			n, from, err := c.conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				time.Sleep(10 * time.Millisecond) // Windows also reports a closed port here
				continue
			}
			if from.Addr().Unmap() == c.to.Addr() && n >= headerSize && binary.BigEndian.Uint16(buf[4:]) == c.id {
				return response(buf[:n], c.protocol, opcode)
			}
		}
	}
	return nil, false, errors.New("no answer")
}

// request builds a read request: a 10-byte header, with zero as its result, and the body.
func request(protocol, opcode, id uint16, body ...byte) []byte {
	p := append(make([]byte, headerSize, headerSize+len(body)), body...)
	be := binary.BigEndian
	be.PutUint16(p, protocol)
	be.PutUint16(p[2:], uint16(len(p)))
	be.PutUint16(p[4:], id)
	be.PutUint16(p[6:], opcode)
	return p
}

// response checks the header of an answer. more means that there are more pages.
func response(data []byte, protocol, opcode uint16) (r *reader, more bool, err error) {
	r = &reader{data: data}
	result := r.u16(8)
	if r.bad || r.u16(0) != int(protocol) || r.u16(2) != len(data) || r.u16(6) != int(opcode) {
		return nil, false, errMalformed
	}
	if result != resultSuccess && result != resultMorePages {
		return nil, false, fmt.Errorf("the device refused the request (code %04x)", result)
	}
	return r, result == resultMorePages, nil
}

// rxSender reads the sending device from the record of a receive channel.
func rxSender(r *reader, at, texts int) string {
	source := map[int]int{0x141C: 46, 0x161E: 50}[r.u16(at)] // per protocol
	r.bad = r.bad || source == 0
	return r.text(r.u16(at+source), texts)
}

// readFlow reads the record of a received flow.
func readFlow(r *reader, at int) rxFlow {
	chain := map[int]int{0x1422: 52, 0x1626: 56}[r.u16(at)] // per protocol
	r.bad = r.bad || chain == 0
	return rxFlow{
		number: r.u16(at + 8), limit: time.Duration(r.u32(at + 24)),
		channels: readChain(r, r.u16(at+chain), r.u16(at+chain+2)),
	}
}

// readChain reads the receive channels of a flow. Every link has a first channel, a count, a
// pointer to the next link, and for each channel its place in the flow. Place 0 means that the
// channel is not part of it.
func readChain(r *reader, places, pointer int) (channels []int) {
	for p := pointer; p != 0 && !r.bad; p = r.u16(p + 4) {
		first, count := r.u16(p), r.u16(p+2)
		if first == 0 && count == 0 {
			break
		}
		// All links together always fit in the answer. If not, the chain goes in circles.
		r.linked += 6 + count
		r.bad = r.bad || r.linked > len(r.data) || first == 0 || count%2 != 0
		for i, place := range r.bytes(p+6, count) {
			r.bad = r.bad || int(place) > places
			if place != 0 {
				channels = append(channels, first+i)
			}
		}
	}
	return channels
}

// reader reads big-endian numbers and texts without going out of bounds. If something is wrong,
// bad stays set and all values after that mean nothing.
type reader struct {
	data   []byte
	bad    bool
	linked int // see readChain
}

func (r *reader) bytes(offset, n int) []byte {
	if n > len(r.data)-offset {
		r.bad = true
		return make([]byte, n)
	}
	return r.data[offset : offset+n]
}

func (r *reader) u8(offset int) int     { return int(r.bytes(offset, 1)[0]) }
func (r *reader) u16(offset int) int    { return int(binary.BigEndian.Uint16(r.bytes(offset, 2))) }
func (r *reader) u32(offset int) uint32 { return binary.BigEndian.Uint32(r.bytes(offset, 4)) }

// text reads a name that ends with a zero byte. Pointer 0 means no text.
func (r *reader) text(pointer, minimum int) string {
	const longest = 31 * 4 // Dante allows 31 characters
	if pointer == 0 {
		return ""
	}
	if pointer < minimum || pointer >= len(r.data) {
		r.bad = true
		return ""
	}
	text, _, found := bytes.Cut(r.data[pointer:], []byte{0})
	if !found || len(text) > longest || !utf8.Valid(text) {
		r.bad = true
		return ""
	}
	return printable(string(text))
}

// printable replaces control characters, so a name from the network cannot upset a terminal.
func printable(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return unicode.ReplacementChar
	}, s)
}
