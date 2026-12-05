package rtsp

import (
	"encoding/binary"
	"errors"
)

// Packet is a parsed RTP packet (RFC 3550).
type Packet struct {
	Marker      bool
	PayloadType uint8
	Seq         uint16
	Timestamp   uint32
	Payload     []byte
}

func ParseRTP(b []byte) (Packet, error) {
	if len(b) < 12 || b[0]>>6 != 2 {
		return Packet{}, errors.New("rtp: bad packet")
	}
	p := Packet{
		Marker:      b[1]&0x80 != 0,
		PayloadType: b[1] & 0x7f,
		Seq:         binary.BigEndian.Uint16(b[2:]),
		Timestamp:   binary.BigEndian.Uint32(b[4:]),
	}
	off := 12 + int(b[0]&0x0f)*4
	if b[0]&0x10 != 0 { // header extension
		if len(b) < off+4 {
			return Packet{}, errors.New("rtp: short extension")
		}
		off += 4 + int(binary.BigEndian.Uint16(b[off+2:]))*4
	}
	end := len(b)
	if b[0]&0x20 != 0 && end > 0 { // padding
		end -= int(b[end-1])
	}
	if off > end {
		return Packet{}, errors.New("rtp: short packet")
	}
	p.Payload = b[off:end]
	return p, nil
}

var startCode = []byte{0, 0, 0, 1}

// H264Depacketizer turns RTP payloads (RFC 6184: single NAL, STAP-A, FU-A)
// into access units. An access unit ends at the marker bit or when the RTP
// timestamp changes. Keyframes get SPS/PPS prepended if the camera did not
// send them in-band, so every keyframe can start decoding on its own.
type H264Depacketizer struct {
	SPS, PPS []byte

	nals    [][]byte
	ts      uint32
	have    bool
	fu      []byte
	lastSeq uint16
	seqOK   bool
	broken  bool // a packet was lost inside this access unit
}

func (d *H264Depacketizer) Push(p Packet) []AccessUnit {
	var out []AccessUnit
	if d.seqOK && p.Seq != d.lastSeq+1 {
		d.fu = nil
		d.broken = true
	}
	d.lastSeq, d.seqOK = p.Seq, true

	if d.have && p.Timestamp != d.ts {
		if au, ok := d.flush(); ok {
			out = append(out, au)
		}
	}
	d.ts, d.have = p.Timestamp, true

	pl := p.Payload
	if len(pl) == 0 {
		return out
	}
	switch typ := pl[0] & 0x1f; {
	case typ >= 1 && typ <= 23:
		d.addNAL(pl)
	case typ == 24: // STAP-A
		for b := pl[1:]; len(b) >= 2; {
			n := int(binary.BigEndian.Uint16(b))
			if len(b) < 2+n {
				break
			}
			d.addNAL(b[2 : 2+n])
			b = b[2+n:]
		}
	case typ == 28: // FU-A
		if len(pl) < 2 {
			break
		}
		start, end := pl[1]&0x80 != 0, pl[1]&0x40 != 0
		if start {
			d.fu = append(d.fu[:0], (pl[0]&0xe0)|(pl[1]&0x1f))
		} else if d.fu == nil {
			break // missed the start fragment
		}
		d.fu = append(d.fu, pl[2:]...)
		if end {
			d.addNAL(d.fu)
			d.fu = nil
		}
	}
	if p.Marker {
		if au, ok := d.flush(); ok {
			out = append(out, au)
		}
	}
	return out
}

func (d *H264Depacketizer) addNAL(n []byte) {
	switch n[0] & 0x1f {
	case 7:
		d.SPS = append([]byte(nil), n...)
	case 8:
		d.PPS = append([]byte(nil), n...)
	case 9: // access unit delimiter: drop
		return
	}
	d.nals = append(d.nals, append([]byte(nil), n...))
}

func (d *H264Depacketizer) flush() (AccessUnit, bool) {
	nals, broken := d.nals, d.broken
	d.nals, d.have, d.broken, d.fu = nil, false, false, nil
	if len(nals) == 0 || broken {
		return AccessUnit{}, false
	}
	var key, hasSPS, hasPPS bool
	for _, n := range nals {
		switch n[0] & 0x1f {
		case 5:
			key = true
		case 7:
			hasSPS = true
		case 8:
			hasPPS = true
		}
	}
	var data []byte
	if key && !hasSPS && d.SPS != nil {
		data = append(append(data, startCode...), d.SPS...)
	}
	if key && !hasPPS && d.PPS != nil {
		data = append(append(data, startCode...), d.PPS...)
	}
	for _, n := range nals {
		data = append(append(data, startCode...), n...)
	}
	return AccessUnit{RTPTime: d.ts, Key: key, Data: data}, true
}

// Extradata returns SPS and PPS in Annex-B form.
func (d *H264Depacketizer) Extradata() []byte {
	var b []byte
	if d.SPS != nil {
		b = append(append(b, startCode...), d.SPS...)
	}
	if d.PPS != nil {
		b = append(append(b, startCode...), d.PPS...)
	}
	return b
}

// Clock maps 90 kHz RTP timestamps to wall-clock nanoseconds, unwrapping
// the 32-bit counter and re-anchoring if it drifts from the system clock.
type Clock struct {
	base     int64 // wall ns at anchor
	anchor   int64 // unwrapped RTP ticks at anchor
	last     uint32
	unwrap   int64
	started  bool
	MaxDrift int64
}

func (c *Clock) Wall(rtp uint32, now int64) int64 {
	if !c.started {
		c.started, c.last, c.unwrap, c.base, c.anchor = true, rtp, int64(rtp), now, int64(rtp)
		if c.MaxDrift == 0 {
			c.MaxDrift = 2e9
		}
		return now
	}
	c.unwrap += int64(int32(rtp - c.last))
	c.last = rtp
	ts := c.base + (c.unwrap-c.anchor)*1e9/90000
	if d := ts - now; d > c.MaxDrift || d < -c.MaxDrift {
		c.base, c.anchor, ts = now, c.unwrap, now
	}
	return ts
}
