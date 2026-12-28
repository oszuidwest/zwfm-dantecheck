package dante

import (
	"encoding/hex"
	"errors"
	"time"
)

// maxCount is far above what a Dante device supports. Higher numbers are not believed.
const maxCount = 1024

// Record types in a heartbeat. The others say nothing about audio flows.
const (
	recordLatency = 0x8003
	recordLate    = 0x8004
)

// heartbeat is one status message. Every Dante device multicasts a few of them per second.
type heartbeat struct {
	id       string // 16 hexadecimal digits
	sequence uint16
	slots    int                   // places for received flows, also the empty ones
	latency  map[int]time.Duration // per slot, only if measured
	late     map[int]uint32        // per slot, counted by the device itself
}

// parseHeartbeat reads a 32-byte header and the records after it. All numbers are big-endian.
func parseHeartbeat(data []byte) (*heartbeat, error) {
	const header = 32
	r := &reader{data: data}
	h := &heartbeat{
		sequence: uint16(r.u16(4)), id: hex.EncodeToString(r.bytes(8, 8)),
		latency: map[int]time.Duration{}, late: map[int]uint32{},
	}
	r.bad = r.bad || r.u16(0) != 0xFFFE || r.u16(2) != len(data)
	for at := header; at != len(data) && !r.bad; {
		size := r.u16(at)
		record := r.bytes(at, size)
		r.bad = r.bad || size < 4 || size%4 != 0
		if kind := r.u16(at + 2); !r.bad && (kind == recordLatency || kind == recordLate) {
			h.add(kind, &reader{data: record})
		}
		at += size
	}
	if r.bad {
		return nil, errors.New("not a valid heartbeat")
	}
	return h, nil
}

// add reads a record with one number per slot. A record that makes no sense is skipped: the
// rest of the message still counts.
func (h *heartbeat) add(kind int, r *reader) {
	start := 8 + r.u16(4)
	count, first, values := r.u16(start), r.u16(start+2), r.u16(start+4)
	rate := time.Duration(1)
	if kind == recordLatency {
		rate = time.Duration(r.u32(start + 8)) // samples per second
	}
	r.bytes(values, 4*min(count, maxCount)) // never more memory than a real message needs
	if r.bad || values < start || rate == 0 || first+count > maxCount {
		return
	}
	h.slots = max(h.slots, first+count)
	for i := range count {
		v := r.u32(values + 4*i)
		switch {
		case kind == recordLate:
			h.late[first+i] = v
		case v > 0: // zero means no measurement
			h.latency[first+i] = time.Duration(v) * time.Second / rate
		}
	}
}

// sequence follows the message counter of one device.
type sequence struct {
	last uint16
	at   time.Time // zero before the first message
}

// next returns how many messages were lost before this one. fresh is false for a message that
// was already seen or arrives too late.
func (s *sequence) next(number uint16, now time.Time) (missed int, fresh bool) {
	const (
		perSecond = 10 // devices send 2 to 4 messages per second
		margin    = 20
		window    = 64
	)
	elapsed, first := now.Sub(s.at), s.at.IsZero()
	ahead, behind := int(number-s.last), int(s.last-number)
	if !first && (ahead == 0 || behind < window && elapsed < 5*time.Second) {
		return 0, false
	}
	s.last, s.at = number, now
	if first || ahead > margin+int(elapsed.Seconds()*perSecond) {
		return 0, true // the device started counting again
	}
	return ahead - 1, true
}
