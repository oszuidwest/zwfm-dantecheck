package dante

import (
	"encoding/binary"
	"encoding/hex"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var loopback = netip.MustParseAddr("127.0.0.1")

func listen(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// serve runs a fake device that answers each request with any number of messages.
func serve(t *testing.T, answer func(request []byte) [][]byte) netip.AddrPort {
	t.Helper()
	conn := listen(t)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			for _, reply := range answer(buf[:n]) {
				_, _ = conn.WriteToUDPAddrPort(reply, from)
			}
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// message builds an answer from hexadecimal text, and fills in its length. These messages are
// made by hand, separate from the simulation.
func message(t testing.TB, parts ...string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(strings.Join(parts, ""), " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
	return b
}

// record builds a record with these numbers at these places.
func record(size int, values map[int]int) string {
	b := make([]byte, size)
	for at, v := range values {
		binary.BigEndian.PutUint16(b[at:], uint16(v))
	}
	return hex.EncodeToString(b)
}

func TestResponse(t *testing.T) {
	t.Parallel()
	const good = "280f 0000 0001 1000 0001"
	if _, more, err := response(message(t, good), protocol280F, opChannelCount); more || err != nil {
		t.Errorf("%v, %v", more, err)
	}
	if _, more, err := response(message(t, "280f 0000 0001 1000 8112"), protocol280F, opChannelCount); !more || err != nil {
		t.Errorf("more pages: %v, %v", more, err)
	}
	short := message(t, good)
	short[3]--
	for name, m := range map[string][]byte{
		"other protocol": message(t, "2809 0000 0001 1000 0001"), "other opcode": message(t, "280f 0000 0001 1001 0001"),
		"refusal": message(t, "280f 0000 0001 1000 0022"), "wrong length": short, "too short": message(t, "280f 0000 0001"),
	} {
		if _, _, err := response(m, protocol280F, opChannelCount); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestRxSender(t *testing.T) {
	t.Parallel()
	for kind, source := range map[int]int{0x141C: 46, 0x161E: 50} {
		parse := func(kind, pointer int, text string) (string, bool) {
			r := &reader{data: message(t, strings.Repeat("00", 20), record(60, map[int]int{0: kind, source: pointer}), text)}
			return rxSender(r, 20, 20), !r.bad
		}
		longest := strings.Repeat("41", 31*4)
		for name, c := range map[string]struct {
			kind, pointer int
			text, want    string
			ok            bool
		}{
			"name":               {kind, 80, "4d 49 58 00", "MIX", true},
			"no subscription":    {kind, 0, "", "", true},
			"control characters": {kind, 80, "41 1b 42 00", "A\ufffdB", true},
			"longest name":       {kind, 80, longest + "00", strings.Repeat("A", 31*4), true},
			"too long":           {kind, 80, longest + "41 00", "", false},
			"no end":             {kind, 80, "41 42", "", false},
			"out of bounds":      {kind, 0xff00, "41 00", "", false},
			"in the header":      {kind, 4, "41 00", "", false},
			"unknown record":     {0x1234, 80, "41 00", "", false},
		} {
			if got, ok := parse(c.kind, c.pointer, c.text); ok != c.ok || ok && got != c.want {
				t.Errorf("%04x, %s: %q, %v", kind, name, got, ok)
			}
		}
	}
}

func TestReadFlow(t *testing.T) {
	t.Parallel()
	const at = 20 + 92 // here the chain starts
	for kind, chain := range map[int]int{0x1422: 52, 0x1626: 56} {
		parse := func(kind int, links string) (rxFlow, bool) {
			fields := map[int]int{0: kind, 8: 3, 24: 0x98, 26: 0x9680, chain: 4, chain + 2: at}
			r := &reader{data: message(t, strings.Repeat("00", 20), record(92, fields), links)}
			return readFlow(r, 20), !r.bad
		}
		// Channels 11 and 12, and then channel 2.
		f, ok := parse(kind, "000b 0002 0078 0102"+"0001 0002 0000 0003")
		if !ok || f.number != 3 || f.limit != 10*time.Millisecond || !slices.Equal(f.channels, []int{11, 12, 2}) {
			t.Errorf("%04x: %+v, %v", kind, f, ok)
		}
		for name, links := range map[string]string{
			"chain in circles": "000b 0002 0070 0102", "chain out of bounds": "000b 0002 fff0 0102",
			"place that does not exist": "000b 0002 0000 0105", "link without a channel": "0000 0002 0000 0102",
		} {
			if _, ok := parse(kind, links); ok {
				t.Errorf("%s was accepted", name)
			}
		}
		if _, ok := parse(0x1234, "0000 0000 0000 0000"); ok {
			t.Error("an unknown record was accepted")
		}
	}
}

func TestProtocolFor(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]uint16{
		"2.8.9": 0x2809, "2.8.13": 0x2809, "2.8.15": 0x280F, "3.0.0": 0x280F,
		"2.8.8": 0, "2.7.41": 0, "2.8": 0, "": 0, "a.b.c": 0,
	} {
		if got, err := protocolFor(version); got != want || (err == nil) != (want != 0) {
			t.Errorf("%q: %04x, %v", version, got, err)
		}
	}
}

func TestSource(t *testing.T) {
	t.Parallel()
	s := &setup{
		slots:   32,
		senders: []string{"PLAYER", "PLAYER", "MIXER", ""},
		flows:   []rxFlow{{1, 1000, []int{1, 2}}, {2, 2000, []int{3}}, {3, 3000, []int{1, 3}}, {4, 4000, []int{4}}, {5, 5000, nil}, {6, 6000, []int{1, 9}}},
	}
	for _, c := range []struct {
		slot, slots int
		sender      string
		limit       time.Duration
	}{
		{0, 32, "PLAYER", 1000},
		{1, 32, "MIXER", 2000},
		{2, 32, "", 3000}, // two senders in one flow
		{3, 32, "", 4000}, // a channel without a subscription
		{4, 32, "", 5000}, // channels unknown
		{5, 32, "", 6000}, // a channel that does not exist
		{6, 32, "", 0},    // no such flow
		{0, 64, "", 0},    // more slots than flows, so the order is not certain
	} {
		if sender, limit := s.source(c.slot, c.slots); sender != c.sender || limit != c.limit {
			t.Errorf("slot %d of %d: %q, %d", c.slot, c.slots, sender, limit)
		}
	}
}

func TestAskRepeatsAndSkipsOldAnswers(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	to := serve(t, func(request []byte) [][]byte {
		if requests.Add(1) == 1 {
			return nil // the first request is lost
		}
		good := append(slices.Clone(request[:8]), 0, 1, 'g', 0)
		good[3] = byte(len(good))
		old := slices.Clone(good)
		old[5]--
		old[10] = 'o'
		return [][]byte{{1, 2, 3}, old, good}
	})
	c := &client{conn: listen(t), to: to, protocol: protocol2809}
	if r, _, err := c.ask(t.Context(), opChannelCount); err != nil || r.u8(10) != 'g' {
		t.Errorf("%+v, %v", r, err)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("%d requests", n)
	}
}

func TestReadSetupFromSilentDevice(t *testing.T) {
	t.Parallel()
	to := serve(t, func([]byte) [][]byte { return nil })
	if _, err := readSetup(t.Context(), loopback, to, "2.8.15"); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Error(err)
	}
}

// Without an answer about the flows, the flows that were read before still count.
func TestReadDevicesKeepsFlows(t *testing.T) {
	t.Parallel()
	to := serve(t, func(request []byte) [][]byte {
		b := make([]byte, 50) // no channels, no records
		copy(b, request[:8])
		b[3], b[9] = 50, resultSuccess
		if request[6] == opRxFlowStatus>>8 {
			b[9] = 0x22 // refused
		}
		return [][]byte{b}
	})
	n := testNetwork()
	n.adapter = Adapter{IP: loopback, Subnet: netip.MustParsePrefix("127.0.0.0/8")}
	n.announced["mixer"] = &announcement{name: "MIXER", id: mixerID, port: to.Port(), version: "2.8.15"}
	n.receive(time.Now(), loopback, &heartbeat{id: mixerID, sequence: 1})
	d := n.devices[mixerID]
	n.readDevices(t.Context())
	if d.setup == nil {
		t.Fatal("the rest of the setup is lost")
	}
	known := &setup{flows: []rxFlow{{number: 1}}}
	d.setup, d.asked = known, time.Time{}
	n.readDevices(t.Context())
	if d.setup != known {
		t.Errorf("the flows are lost: %+v", d.setup)
	}
}

// A device that keeps saying "there is more" must not hold us up.
func TestPagesEnd(t *testing.T) {
	t.Parallel()
	for name, numbers := range map[string]func(first int) []int{
		"empty page":          func(int) []int { return nil },
		"always the same":     func(int) []int { return []int{1, 2} },
		"number stays":        func(int) []int { return []int{1, 1} },
		"numbers without end": func(first int) []int { return []int{first, first + 1} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			to := serve(t, func(request []byte) [][]byte {
				b := slices.Concat(request[:8], []byte{0x81, 0x12}, make([]byte, 12))
				for i, number := range numbers(int(binary.BigEndian.Uint16(request[20:]))) {
					b[17]++
					binary.BigEndian.PutUint16(b[18+2*i:], uint16(22+8*i))
					b = append(b, 0, 0, 0, byte(number), 0, 0, 0, mediaAudio)
				}
				b[3] = byte(len(b))
				return [][]byte{b}
			})
			c := &client{conn: listen(t), to: to, protocol: protocol280F}
			asked := 0
			err := c.pages(t.Context(), opRxFlowStatus, 32, func(r *reader, at, _ int) int { asked++; return r.u16(at + 2) })
			if err == nil || asked > 33 {
				t.Errorf("%d records, %v", asked, err)
			}
		})
	}
}

func FuzzReader(f *testing.F) {
	f.Add(make([]byte, 60))
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = parseHeartbeat(data)
		_ = rxSender(&reader{data: data}, 18, 20)
		_ = readFlow(&reader{data: data}, 18)
	})
}
