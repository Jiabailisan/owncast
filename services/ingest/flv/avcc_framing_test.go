package flv

import "testing"

func TestFeedAVCCNALUsDoesNotMisidentify257ByteNALUAsAnnexB(t *testing.T) {
	insp := NewInspector()

	// Construct a 257-byte AVCC NALU whose 4-byte big-endian length prefix is
	// 00 00 01 01 (which starts with 00 00 01, identical to a 3-byte Annex-B
	// start code). The NALU itself is a non-IDR P-slice (0x21 0xC0 ... ->
	// first_mb_in_slice=0, slice_type=0/P) with zero B-frames.
	nalu := make([]byte, 257)
	nalu[0] = 0x21
	nalu[1] = 0xC0 // Exp-Golomb: 1 (first_mb=0), 1 (slice_type=0=P)

	payload := make([]byte, 4+len(nalu))
	payload[0] = 0x00
	payload[1] = 0x00
	payload[2] = 0x01
	payload[3] = 0x01
	copy(payload[4:], nalu)

	if !validAVCCFraming(payload, 4) {
		t.Fatal("expected exact 257-byte AVCC payload to validate as AVCC")
	}

	insp.FeedVideo(VideoFormatAVC, AVCPacketNALU, payload, 100)
	info := insp.Snapshot()
	if info.HasBFrames {
		t.Fatalf("257-byte P-slice AVCC NALU was misidentified as having B-frames: %+v", info)
	}
}
