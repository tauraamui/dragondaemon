package rtsp

import (
	"bytes"
	"encoding/binary"
	"net/url"
	"strings"
	"testing"
)

func rtp(seq uint16, ts uint32, marker bool, payload []byte) Packet {
	b := make([]byte, 12, 12+len(payload))
	b[0] = 0x80
	b[1] = 96
	if marker {
		b[1] |= 0x80
	}
	binary.BigEndian.PutUint16(b[2:], seq)
	binary.BigEndian.PutUint32(b[4:], ts)
	p, err := ParseRTP(append(b, payload...))
	if err != nil {
		panic(err)
	}
	return p
}

func TestDepacketizeKeyframe(t *testing.T) {
	sps, pps := []byte{0x67, 1, 2}, []byte{0x68, 3}
	d := &H264Depacketizer{SPS: sps, PPS: pps}
	idr := append([]byte{0x65}, bytes.Repeat([]byte{9}, 3000)...)
	// FU-A: indicator keeps NRI, header carries S/E + type.
	fu := func(first, last bool, chunk []byte) []byte {
		h := byte(5)
		if first {
			h |= 0x80
		}
		if last {
			h |= 0x40
		}
		return append([]byte{0x7c, h}, chunk...)
	}
	var aus []AccessUnit
	aus = append(aus, d.Push(rtp(1, 900, false, fu(true, false, idr[1:1500])))...)
	aus = append(aus, d.Push(rtp(2, 900, true, fu(false, true, idr[1500:])))...)
	if len(aus) != 1 || !aus[0].Key {
		t.Fatalf("got %d AUs, key=%v", len(aus), len(aus) > 0 && aus[0].Key)
	}
	want := bytes.Join([][]byte{nil, sps, pps, {0x65}}, startCode)
	want = append(want, idr[1:]...)
	if !bytes.Equal(aus[0].Data, want) {
		t.Errorf("keyframe AU not SPS+PPS+IDR (len %d vs %d)", len(aus[0].Data), len(want))
	}

	// STAP-A with two slices, then a timestamp change flushes without a marker.
	stap := []byte{0x18, 0, 2, 0x41, 7, 0, 2, 0x41, 8}
	if got := d.Push(rtp(3, 3900, false, stap)); len(got) != 0 {
		t.Fatalf("flushed early")
	}
	got := d.Push(rtp(4, 6900, true, []byte{0x41, 1}))
	if len(got) != 2 || got[0].Key || !bytes.Equal(got[0].Data, []byte{0, 0, 0, 1, 0x41, 7, 0, 0, 0, 1, 0x41, 8}) {
		t.Fatalf("STAP-A AU = %+v", got)
	}

	// A lost packet inside an AU drops that AU instead of emitting garbage.
	d.Push(rtp(5, 9900, false, fu(true, false, idr[1:100])))
	if got := d.Push(rtp(7, 9900, true, fu(false, true, idr[100:200]))); len(got) != 0 {
		t.Fatalf("emitted AU despite loss")
	}
}

func TestClockUnwrap(t *testing.T) {
	var c Clock
	now := int64(1e18)
	c.Wall(0xffffff00, now)
	if got := c.Wall(0x00000100, now); got != now+int64(0x200)*1e9/90000 {
		t.Errorf("wrap: got %d", got-now)
	}
}

func TestDigest(t *testing.T) {
	a := parseAuth(`Digest realm="BC Streaming Media", nonce="abc"`, url.UserPassword("admin", "pw"))
	h := a.header("DESCRIBE", "rtsp://cam/x")
	want := md5hex(md5hex("admin:BC Streaming Media:pw") + ":abc:" + md5hex("DESCRIBE:rtsp://cam/x"))
	if !strings.Contains(h, `response="`+want+`"`) {
		t.Errorf("digest header %s", h)
	}
}
