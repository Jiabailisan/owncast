// Package mpegts is a minimal MPEG-TS / H.264 inspector for SRT ingest.
//
// It consumes the MPEG-TS byte stream produced by an SRT publisher and extracts
// the source properties Owncast needs: video/audio codec, H.264 profile and
// level, resolution, frame rate and whether the stream uses B-frames (used for
// WebRTC copy eligibility). It is deliberately a probe, not a decoder: it never
// buffers more than a bounded amount of data and ignores anything it cannot
// parse.
package mpegts

import (
	"encoding/binary"
	"sync"
)

// valueUnknown is the codec/name fallback used when a stream cannot be
// identified.
const valueUnknown = "unknown"

const (
	// tsPacketSize is the fixed MPEG-TS packet size.
	tsPacketSize = 188
	// tsSyncByte starts every MPEG-TS packet.
	tsSyncByte = 0x47
	// pmtPIDMask extracts the 13-bit PID from two header bytes.
	pmtPIDMask = 0x1fff
	// maxESBuffer caps the retained elementary-stream tail.
	maxESBuffer = 8 << 20
	// maxVideoProbeBytes caps total H.264 ES bytes scanned when no SPS or coded
	// slice has been found at all, preventing a non-Annex-B PID from burning
	// CPU indefinitely.
	maxVideoProbeBytes = 4 << 20
	// slicesForBFrameDecision is how many slice headers to inspect before
	// reporting the B-frame verdict.
	slicesForBFrameDecision = 60
)

// MPEG-TS stream type values we classify.
const (
	streamTypePrivatePES = 0x06
	streamTypeH264       = 0x1b
	streamTypeHEVC       = 0x24
	streamTypeMPEG1Video = 0x01
	streamTypeMPEG2Video = 0x02
	streamTypeMPEG4Video = 0x10
	streamTypeAACADTS    = 0x0f
	streamTypeAACLATM    = 0x11
	streamTypeMP3a       = 0x03
	streamTypeMP3b       = 0x04
	streamTypeAC3        = 0x81
	streamTypeEAC3       = 0x87
)

// SourceInfo is the inspected source properties. Zero values mean "unknown".
type SourceInfo struct {
	VideoCodec    string
	AudioCodec    string
	Profile       string
	Level         string
	Width         int
	Height        int
	FPS           float64
	FPSValid      bool
	HasBFrames    bool
	BFrameChecked bool
	VideoStreamTY byte
	AudioStreamTY byte

	// Rolling media-time bitrate estimates from PES payload byte counts.
	// Valid flags gate the N/A semantics: a value is only exposed once the
	// inspector has observed enough media time.
	VideoBitrateKbps  float64
	VideoBitrateValid bool
	AudioBitrateKbps  float64
	AudioBitrateValid bool

	// AAC details parsed from ADTS headers. Zero values mean unknown (the
	// audio is not AAC or no complete ADTS frame was observed yet).
	AudioProfile     string
	AudioSampleRate  int
	AudioChannels    int
	AudioCodecDetail string
}

// Inspector is an io.Writer that inspects an MPEG-TS stream. It is safe for
// concurrent Write/Snapshot use.
type Inspector struct {
	mu sync.RWMutex

	carry []byte

	pmtPID   uint16
	pmtFound bool
	videoPID uint16
	audioPID uint16

	es            []byte
	esScanPos     int
	esHasStart    bool
	esStartOffset int
	esStartLen    int
	esProbedBytes int
	sliceTypes    map[uint]int
	sliceCount    int

	videoRate       sourceBitrateTracker
	audioRate       sourceBitrateTracker
	videoPES        pesAccumulator
	audioPES        pesAccumulator
	audioES         []byte
	audioDetailsSet bool

	info SourceInfo
}

// NewInspector returns an empty inspector.
func NewInspector() *Inspector {
	return &Inspector{
		sliceTypes: make(map[uint]int),
	}
}

// Write consumes MPEG-TS bytes. It always reports success; malformed data is
// ignored so a corrupt packet cannot terminate ingest.
func (i *Inspector) Write(p []byte) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	var buf []byte
	if len(i.carry) == 0 {
		buf = p
	} else {
		i.carry = append(i.carry, p...)
		buf = i.carry
	}
	consumed := 0
	for len(buf)-consumed >= tsPacketSize {
		// Resynchronise on the next packet boundary if needed.
		if buf[consumed] != tsSyncByte {
			next := -1
			for offset := 1; offset < len(buf)-consumed; offset++ {
				if buf[consumed+offset] == tsSyncByte {
					next = consumed + offset
					break
				}
			}
			if next < 0 {
				consumed = len(buf)
				break
			}
			consumed = next
			continue
		}
		packet := buf[consumed : consumed+tsPacketSize]
		i.consumePacket(packet)
		consumed += tsPacketSize
	}

	if consumed < len(buf) {
		i.carry = append(i.carry[:0], buf[consumed:]...)
	} else if len(i.carry) > 0 {
		i.carry = i.carry[:0]
	}
	return len(p), nil
}

func (i *Inspector) consumePacket(packet []byte) {
	header1 := packet[1]
	payloadStart := header1&0x40 != 0
	pid := binary.BigEndian.Uint16(packet[1:3]) & pmtPIDMask
	// adaptation_field_control lives in the fourth TS header byte (packet[3]),
	// bits 5-4. Reading it from packet[1] (which carries the PUSI bit) makes
	// the payload offset wrong whenever an adaptation field is present, which
	// corrupts PSI/PES parsing for those packets.
	adaptation := (packet[3] >> 4) & 0x03

	offset := 4
	switch adaptation {
	case 2:
		return // adaptation field only, no payload
	case 3:
		if len(packet) < 5 {
			return
		}
		offset += 1 + int(packet[4])
	}
	if offset >= tsPacketSize {
		return
	}
	payload := packet[offset:]

	switch {
	case pid == 0:
		i.parsePAT(payload, payloadStart)
	case i.pmtFound && pid == i.pmtPID:
		i.parsePMT(payload, payloadStart)
	case i.videoPID != 0 && pid == i.videoPID:
		i.consumeVideoPayload(payload, payloadStart)
	case i.audioPID != 0 && pid == i.audioPID:
		i.consumeAudioPayload(payload, payloadStart)
	}
}

func (i *Inspector) tablePayload(payload []byte, payloadStart bool) []byte {
	if !payloadStart || len(payload) < 1 {
		return nil
	}
	pointer := int(payload[0])
	if pointer+1 >= len(payload) {
		return nil
	}
	return payload[1+pointer:]
}

func (i *Inspector) parsePAT(payload []byte, payloadStart bool) {
	table := i.tablePayload(payload, payloadStart)
	if len(table) < 12 || table[0] != 0x00 {
		return
	}
	sectionLength := int(binary.BigEndian.Uint16(table[1:3]) & 0x0fff)
	end := 3 + sectionLength - 4 // minus CRC
	if end > len(table) {
		end = len(table)
	}
	for pos := 8; pos+4 <= end; pos += 4 {
		programNumber := binary.BigEndian.Uint16(table[pos : pos+2])
		programPID := binary.BigEndian.Uint16(table[pos+2:pos+4]) & pmtPIDMask
		if programNumber != 0 {
			i.pmtPID = programPID
			i.pmtFound = true
			return
		}
	}
}

func (i *Inspector) parsePMT(payload []byte, payloadStart bool) {
	table := i.tablePayload(payload, payloadStart)
	if len(table) < 12 || table[0] != 0x02 {
		return
	}
	sectionLength := int(binary.BigEndian.Uint16(table[1:3]) & 0x0fff)
	end := 3 + sectionLength - 4
	if end > len(table) {
		end = len(table)
	}
	programInfoLength := int(binary.BigEndian.Uint16(table[10:12]) & 0x0fff)
	pos := 12 + programInfoLength
	for pos+5 <= end {
		streamType := table[pos]
		elementaryPID := binary.BigEndian.Uint16(table[pos+1:pos+3]) & pmtPIDMask
		esInfoLength := int(binary.BigEndian.Uint16(table[pos+3:pos+5]) & 0x0fff)
		descStart := pos + 5
		descEnd := descStart + esInfoLength
		if descEnd > end {
			descEnd = end
		}
		esDescriptors := table[descStart:descEnd]
		pos += 5 + esInfoLength

		switch streamType {
		case streamTypeH264, streamTypeHEVC, streamTypeMPEG1Video, streamTypeMPEG2Video, streamTypeMPEG4Video:
			if i.videoPID == 0 {
				i.videoPID = elementaryPID
				i.info.VideoStreamTY = streamType
				if streamType == streamTypeH264 {
					i.info.VideoCodec = "h264"
				} else {
					i.info.VideoCodec = videoCodecName(streamType)
				}
			}
		case streamTypeAACADTS, streamTypeAACLATM, streamTypeMP3a, streamTypeMP3b, streamTypeAC3, streamTypeEAC3:
			if i.audioPID == 0 {
				i.audioPID = elementaryPID
				i.info.AudioStreamTY = streamType
				i.info.AudioCodec = audioCodecName(streamType)
			}
		case streamTypePrivatePES:
			if i.audioPID == 0 && hasOpusDescriptor(esDescriptors) {
				i.audioPID = elementaryPID
				i.info.AudioStreamTY = streamType
				i.info.AudioCodec = "opus"
			}
		}
	}
}

// hasOpusDescriptor detects an Opus elementary stream in MPEG-TS private PES
// (stream_type 0x06) via the standard registration descriptor ("Opus") or DVB
// extension descriptor (0x7f / 0x80).
func hasOpusDescriptor(descriptors []byte) bool {
	for pos := 0; pos+2 <= len(descriptors); {
		tag := descriptors[pos]
		length := int(descriptors[pos+1])
		bodyStart := pos + 2
		bodyEnd := bodyStart + length
		if bodyEnd > len(descriptors) {
			break
		}
		body := descriptors[bodyStart:bodyEnd]
		if tag == 0x05 && len(body) >= 4 && string(body[:4]) == "Opus" {
			return true
		}
		if tag == 0x7f && len(body) >= 1 && body[0] == 0x80 {
			return true
		}
		pos = bodyEnd
	}
	return false
}

func (i *Inspector) scanNALs() {
	buf := i.es
	searchFrom := 0
	consumedUpTo := 0
	hasIncompleteStart := false
	incompleteStart := 0
	incompleteStartLen := 0

	for {
		var start, startLen int
		if searchFrom == 0 && i.esHasStart {
			// Reuse the already-located start code of the incomplete NAL so we
			// never skip past it or rescan from offset 0.
			start = i.esStartOffset
			startLen = i.esStartLen
			i.esHasStart = false
		} else {
			firstFrom := searchFrom
			// When the buffer contains no start code yet, resume the first
			// search near where the previous packet ended (minus 3 bytes for a
			// 4-byte start code split across packets), preventing O(N^2) scans.
			if searchFrom == 0 && i.esScanPos > 3 {
				firstFrom = i.esScanPos - 3
			}
			start, startLen = findStartCode(buf, firstFrom)
			if start < 0 {
				i.esScanPos = len(buf)
				break
			}
		}
		nextFrom := start + startLen + 1
		// For the first incomplete NAL in the buffer, resume searching for its
		// terminating start code near where the previous packet ended (minus 3
		// bytes for a 4-byte start code split across packets), turning O(N^2)
		// per-packet rescanning into O(N).
		if searchFrom == 0 && i.esScanPos > nextFrom+3 {
			nextFrom = i.esScanPos - 3
		}
		next, _ := findStartCode(buf, nextFrom)
		if next < 0 {
			hasIncompleteStart = true
			incompleteStart = start
			incompleteStartLen = startLen
			i.esScanPos = len(buf)
			break
		}
		nal := buf[start+startLen : next]
		i.handleNAL(nal)
		consumedUpTo = next
		searchFrom = next
		i.esScanPos = 0
	}

	if i.videoProbeComplete() {
		i.es = nil
		i.esScanPos = 0
		i.esHasStart = false
		return
	}

	if consumedUpTo > 0 {
		remaining := len(buf) - consumedUpTo
		copy(buf, buf[consumedUpTo:])
		i.es = buf[:remaining]
		i.esScanPos = remaining
		if hasIncompleteStart {
			i.esHasStart = true
			i.esStartOffset = incompleteStart - consumedUpTo
			i.esStartLen = incompleteStartLen
		}
	} else if hasIncompleteStart {
		i.esHasStart = true
		i.esStartOffset = incompleteStart
		i.esStartLen = incompleteStartLen
	}
}

// videoProbeComplete reports whether SPS geometry/profile and the B-frame
// verdict have all been decided, after which the inspector only needs O(1) PES
// byte accounting for rolling bitrate and can stop scanning NAL bytes.
func (i *Inspector) videoProbeComplete() bool {
	return i.info.BFrameChecked && i.info.Width > 0 && i.info.Height > 0 && i.info.Profile != ""
}

// findStartCode returns the index and length (3 or 4) of the next Annex-B start
// code at or after from, or -1.
func findStartCode(buf []byte, from int) (int, int) {
	if from < 0 {
		from = 0
	}
	for i := from; i+3 <= len(buf); i++ {
		if buf[i] != 0x00 || buf[i+1] != 0x00 {
			continue
		}
		if buf[i+2] == 0x01 {
			return i, 3
		}
		if i+4 <= len(buf) && buf[i+2] == 0x00 && buf[i+3] == 0x01 {
			return i, 4
		}
	}
	return -1, 0
}

func (i *Inspector) handleNAL(nal []byte) {
	if len(nal) < 1 {
		return
	}
	if !i.info.BFrameChecked && (nal[0]&0x1f == 1 || nal[0]&0x1f == 5) {
		// Record the histogram before the shared probe consumes the slice, so
		// the diagnostics keep the same meaning.
		if sliceType, ok := sliceTypeOf(nal); ok {
			i.sliceTypes[sliceType]++
		}
	}
	analyzeNAL(&i.info, &i.sliceCount, nal)
}

// sliceTypeOf returns the normalized slice_type of a coded slice NAL.
// Only the first few bytes are needed for two Exp-Golomb integers
// (first_mb_in_slice and slice_type), so unescaping runs into a small stack
// buffer to avoid per-frame heap allocations on the ingest hot path.
func sliceTypeOf(nal []byte) (uint, bool) {
	if len(nal) < 2 {
		return 0, false
	}
	var rbsp [16]byte
	n := 0
	zeros := 0
	for _, b := range nal[1:] {
		if zeros >= 2 && b == 0x03 {
			zeros = 0
			continue
		}
		rbsp[n] = b
		n++
		if n == len(rbsp) {
			break
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	r := newBitReader(rbsp[:n])
	if _, err := r.readUE(); err != nil { // first_mb_in_slice
		return 0, false
	}
	sliceType, err := r.readUE()
	if err != nil {
		return 0, false
	}

	return sliceType % 5, true
}

// BFrameDecided reports whether the B-frame verdict has been reached. It is a
// single locked boolean read, so the ingest read path can poll it after every
// write without copying the whole snapshot.
func (i *Inspector) BFrameDecided() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()

	return i.info.BFrameChecked
}

// CopyMetadataReady reports whether the inspector has enough evidence to settle
// a WebRTC copy-vs-transcode decision:
//   - a non-H.264 video codec (always transcoded),
//   - a confirmed B-frame verdict (always transcoded), or
//   - a no-B-frame verdict paired with SPS metadata (profile, level, resolution).
//
// Requiring SPS metadata when HasBFrames is false prevents a mid-GOP stream
// from settling after 60 P-frames before the first keyframe delivers SPS, which
// would falsely fail copy eligibility with unknown profile/resolution/level.
func (i *Inspector) CopyMetadataReady() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()

	if i.info.VideoCodec != "" && i.info.VideoCodec != "h264" {
		return true
	}
	if !i.info.BFrameChecked {
		return false
	}
	if i.info.HasBFrames {
		return true
	}
	return i.info.Profile != "" && i.info.Level != "" && i.info.Width > 0 && i.info.Height > 0
}

// Snapshot returns a copy of the current source properties.
func (i *Inspector) Snapshot() SourceInfo {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.info
}

// SliceTypeHistogram returns the observed H.264 slice types for diagnostics.
// Keys are normalized slice types: 0=P, 1=B, 2=I, 3=SP, 4=SI.
func (i *Inspector) SliceTypeHistogram() map[uint]int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make(map[uint]int, len(i.sliceTypes))
	for k, v := range i.sliceTypes {
		out[k] = v
	}
	return out
}

func videoCodecName(streamType byte) string {
	switch streamType {
	case streamTypeHEVC:
		return "hevc"
	case streamTypeMPEG1Video:
		return "mpeg1video"
	case streamTypeMPEG2Video:
		return "mpeg2video"
	case streamTypeMPEG4Video:
		return "mpeg4"
	default:
		return valueUnknown
	}
}

func audioCodecName(streamType byte) string {
	switch streamType {
	case streamTypeAACADTS, streamTypeAACLATM:
		return "aac"
	case streamTypeMP3a, streamTypeMP3b:
		return "mp3"
	case streamTypeAC3:
		return "ac3"
	case streamTypeEAC3:
		return "eac3"
	default:
		return valueUnknown
	}
}

// unescapeEmulationPrevention removes H.264 emulation-prevention bytes
// (0x03 after two 0x00 bytes) so bit-level parsing sees the original RBSP.
func unescapeEmulationPrevention(data []byte) []byte {
	out := make([]byte, 0, len(data))
	zeros := 0
	for _, b := range data {
		if zeros >= 2 && b == 0x03 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// analyzeNAL updates info from one H.264 NAL unit (no Annex-B start code). It is
// the single implementation of the H.264 probe rules: the MPEG-TS inspector
// (SRT) and the FLV inspector (RTMP) both call it, so the two protocols cannot
// disagree about a source's profile, level, resolution or B-frame state.
//
// sliceCount is the number of coded slices seen so far for this stream.
func analyzeNAL(info *SourceInfo, sliceCount *int, nal []byte) {
	if len(nal) < 1 {
		return
	}
	switch nal[0] & 0x1f {
	case 7: // SPS
		if sps, ok := ParseSPSNAL(nal); ok {
			info.VideoCodec = "h264"
			info.Profile = sps.ProfileName()
			info.Level = sps.Level()
			info.Width = sps.Width
			info.Height = sps.Height
			if sps.FPSValid {
				info.FPS = sps.FPS
				info.FPSValid = true
			}
			// ITU-T H.264 Annex A.2.1: Baseline and Constrained Baseline
			// (profile_idc == 66) forbid B-slices, so a valid SPS settles the
			// no-B-frame verdict immediately without waiting for coded slices.
			if sps.ProfileIDC == 66 && !info.BFrameChecked {
				info.HasBFrames = false
				info.BFrameChecked = true
			}
		}
	case 1, 5: // coded slice (non-IDR / IDR)
		if info.BFrameChecked {
			return
		}
		sliceType, ok := sliceTypeOf(nal)
		if !ok {
			return
		}
		*sliceCount++
		if sliceType == 1 {
			info.HasBFrames = true
			info.BFrameChecked = true
		} else if *sliceCount >= slicesForBFrameDecision && !info.HasBFrames {
			// Enough non-B slices observed to call it a no-B-frame stream.
			info.BFrameChecked = true
		}
	}
}

// ParseSPSNAL parses an H.264 SPS NAL unit: the NAL header byte plus its
// payload, without a start code. It strips the header and the emulation
// prevention bytes, so a caller that holds a NAL unit (the FLV inspector, an RTP
// depacketizer) does not have to reimplement either step.
func ParseSPSNAL(nal []byte) (*SPSInfo, bool) {
	if len(nal) < 2 || nal[0]&0x1f != 7 {
		return nil, false
	}

	return ParseSPS(unescapeEmulationPrevention(nal[1:]))
}

// H264Probe is the protocol-independent H.264 elementary-stream probe. It is
// fed NAL units (with or without Annex-B start codes removed) from any
// container: the MPEG-TS inspector uses the same rules internally, and the FLV
// inspector feeds it the AVCC payload of RTMP video tags.
type H264Probe struct {
	mu         sync.Mutex
	info       SourceInfo
	sliceCount int
}

// FeedNAL analyzes one H.264 NAL unit. Safe for concurrent use.
func (p *H264Probe) FeedNAL(nal []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	analyzeNAL(&p.info, &p.sliceCount, nal)
}

// Complete reports whether both SPS metadata and the B-frame verdict have been
// decided, allowing callers to skip further per-frame NAL parsing.
func (p *H264Probe) Complete() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.info.BFrameChecked && p.info.Width > 0 && p.info.Height > 0 && p.info.Profile != ""
}

// Snapshot returns the current probe state.
func (p *H264Probe) Snapshot() SourceInfo {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.info
}

// Decided reports whether the B-frame verdict has been reached.
func (p *H264Probe) Decided() bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.info.BFrameChecked
}
