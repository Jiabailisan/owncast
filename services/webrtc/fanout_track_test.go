package webrtc

import (
	"testing"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type mutatingTrackWriter struct {
	extID  uint8
	seenID []uint8
}

func (w *mutatingTrackWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	w.seenID = append(w.seenID, header.GetExtensionIDs()...)
	// Simulate TWCC header-extension interceptor mutating header in place.
	_ = header.SetExtension(w.extID, []byte{0x00, 0x01})
	return len(payload), nil
}

func (w *mutatingTrackWriter) Write(b []byte) (int, error) { return len(b), nil }

func TestFanoutTrackIsolatesHeaderExtensionsAcrossViewers(t *testing.T) {
	track := newFanoutTrack(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeH264,
		ClockRate: rtpClockRate,
	}, "video", "owncast-variant-0")

	w1 := &mutatingTrackWriter{extID: 3}
	w2 := &mutatingTrackWriter{extID: 5}
	bindings := []fanoutBinding{
		{id: "v1", ssrc: 1001, payloadType: 96, writeStream: w1},
		{id: "v2", ssrc: 1002, payloadType: 98, writeStream: w2},
	}
	track.snapshot.Store(&bindings)

	pkt := &rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			SequenceNumber: 42,
			Timestamp:      90000,
		},
		Payload: []byte{0x65, 0x88},
	}
	if err := track.WriteRTP(pkt); err != nil {
		t.Fatalf("WriteRTP failed: %v", err)
	}

	if len(w2.seenID) != 0 {
		t.Fatalf("viewer 2 saw viewer 1's mutated header extensions: %v", w2.seenID)
	}
	if len(pkt.Header.Extensions) != 0 {
		t.Fatalf("source packet header extensions were mutated: %v", pkt.Header.Extensions)
	}
}
