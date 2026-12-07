package webrtc

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/owncast/owncast/models"
	"github.com/pion/rtp"
	log "github.com/sirupsen/logrus"
)

// Payload types used on the FFmpeg loopback legs. The transcoder plan builder
// must use these exact values in the FFmpeg argv (-payload_type); Pion rewrites
// them to whatever each viewer negotiated.
const (
	PayloadTypeVideo = 96
	PayloadTypeAudio = 111
)

const (
	loopbackHost          = "127.0.0.1"
	forwarderReadBuffer   = 2048
	forwarderReadDeadline = 200 * time.Millisecond
	defaultVariantFPS     = 30
	audioFrameSamples     = 960 // 20 ms at 48 kHz
	forwarderKindVideo    = "video"

	// loopbackReadBufferBytes is the SO_RCVBUF request for the FFmpeg loopback
	// RTP sockets. Linux clamps it to net.core.rmem_max.
	loopbackReadBufferBytes = 8 << 20

	// rateWindowDuration and rateBucketDuration define the 5-second sliding
	// window used to measure recent RTP video FPS and payload bitrate.
	rateWindowDuration = 5 * time.Second
	rateBucketDuration = 100 * time.Millisecond
	rateWindowBuckets  = int(rateWindowDuration / rateBucketDuration)
)

type rateBucket struct {
	slot         int64
	payloadBytes uint64
	frames       uint64
}

type slidingRateWindow struct {
	mu      sync.Mutex
	firstAt time.Time
	buckets [rateWindowBuckets]rateBucket
}

func (w *slidingRateWindow) record(now time.Time, payloadBytes uint64, frameEnd bool) {
	w.mu.Lock()
	if w.firstAt.IsZero() {
		w.firstAt = now
	}
	slot := now.UnixNano() / int64(rateBucketDuration)
	idx := int(slot % int64(rateWindowBuckets))
	if idx < 0 {
		idx += rateWindowBuckets
	}
	if w.buckets[idx].slot != slot {
		w.buckets[idx] = rateBucket{slot: slot}
	}
	w.buckets[idx].payloadBytes += payloadBytes
	if frameEnd {
		w.buckets[idx].frames++
	}
	w.mu.Unlock()
}

func (w *slidingRateWindow) reset() {
	w.mu.Lock()
	w.firstAt = time.Time{}
	w.buckets = [rateWindowBuckets]rateBucket{}
	w.mu.Unlock()
}

func (w *slidingRateWindow) rates(now time.Time) (fps float64, bitrateKbps float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.firstAt.IsZero() {
		return 0, 0
	}
	elapsed := now.Sub(w.firstAt).Seconds()
	if elapsed < 1 {
		return 0, 0
	}
	if maxSec := rateWindowDuration.Seconds(); elapsed > maxSec {
		elapsed = maxSec
	}
	currentSlot := now.UnixNano() / int64(rateBucketDuration)
	cutoffSlot := now.Add(-rateWindowDuration).UnixNano() / int64(rateBucketDuration)

	var payloadBytes, frames uint64
	for _, b := range w.buckets {
		if b.slot > cutoffSlot && b.slot <= currentSlot {
			payloadBytes += b.payloadBytes
			frames += b.frames
		}
	}
	return float64(frames) / elapsed, float64(payloadBytes) * 8 / elapsed / 1000
}

// MediaLegStats is the health snapshot of one loopback media leg.
type MediaLegStats struct {
	Variant               int     `json:"variant"`
	VideoPackets          uint64  `json:"videoPackets"`
	AudioPackets          uint64  `json:"audioPackets"`
	VideoBytes            uint64  `json:"videoBytes"`
	AudioBytes            uint64  `json:"audioBytes"`
	ParseErrors           uint64  `json:"parseErrors"`
	PayloadTypeMismatches uint64  `json:"payloadTypeMismatches"`
	WriteErrors           uint64  `json:"writeErrors"`
	RebaseCount           uint64  `json:"rebaseCount"`
	ReorderedPackets      uint64  `json:"reorderedPackets"`
	MeasuredVideoFPS      float64 `json:"measuredVideoFps"`
	// VideoBitrateKbps is the average video bitrate measured at this RTP leg
	// since it opened: what the encoder actually produced for this rendition, as
	// opposed to the planned target. Zero until the leg has been open for a
	// second.
	VideoBitrateKbps float64 `json:"videoBitrateKbps"`
	// AudioBitrateKbps is the measured Opus audio bitrate at this RTP leg.
	AudioBitrateKbps float64 `json:"audioBitrateKbps"`
	SPSSeen            bool    `json:"spsSeen"`
	PPSSeen            bool    `json:"ppsSeen"`
	LastKeyframeAgeMs  int64   `json:"lastKeyframeAgeMs"`
	LastPacketAgeMs    int64   `json:"lastPacketAgeMs"`
	VideoLastSequence  uint16  `json:"videoLastSequence"`
	VideoLastTimestamp uint32  `json:"videoLastTimestamp"`
	AudioLastSequence  uint16  `json:"audioLastSequence"`
	AudioLastTimestamp uint32  `json:"audioLastTimestamp"`
}

type forwarderCounters struct {
	packets     atomic.Uint64
	bytes       atomic.Uint64
	frames      atomic.Uint64
	parseErrors atomic.Uint64
	ptMismatch  atomic.Uint64
	writeErrors atomic.Uint64
	rebases     atomic.Uint64
	reordered   atomic.Uint64
	lastPacket  atomic.Int64 // unix nanos
	lastIDR     atomic.Int64 // unix nanos
}

// trackWriter is the subset of webrtc.TrackLocalStaticRTP the forwarder needs.
// It is an interface so the forwarder can be unit-tested with a recording
// writer; production always passes the shared Pion track.
type trackWriter interface {
	WriteRTP(packet *rtp.Packet) error
}

type forwarder struct {
	kind       string
	conn       *net.UDPConn
	track      trackWriter
	expectedPT uint8

	normalizer   *normalizer
	reorder      *reorderBuffer
	reorderReset atomic.Bool

	counters forwarderCounters
	rates    slidingRateWindow

	spsMu sync.RWMutex
	sps   []byte
	pps   []byte

	lastSeq atomic.Uint32
	lastTS  atomic.Uint32

	// packet is reused for every datagram when the reorder buffer is disabled,
	// which removes one allocation and one payload copy per RTP packet.
	packet rtp.Packet

	// nextDeadline throttles SetReadDeadline: re-arming it on every packet is a
	// syscall round-trip on the hottest path in the forwarder.
	nextDeadline time.Time

	// Local batching for slidingRateWindow avoids taking w.mu on every single
	// RTP packet (~1,400/s at 1440p60) by flushing once per 100 ms bucket.
	rateSlot    int64
	rateBytes   uint64
	rateFrames  uint64
	ratePending bool

	startedAt time.Time
}

func newForwarder(kind string, conn *net.UDPConn, track trackWriter,
	clockRate, expectedDelta uint32, payloadType uint8, reorderWindow time.Duration,
) *forwarder {
	f := &forwarder{
		kind:       kind,
		conn:       conn,
		track:      track,
		expectedPT: payloadType,
		normalizer: newNormalizer(clockRate, expectedDelta),
		startedAt:  time.Now(),
	}
	if reorderWindow > 0 {
		f.reorder = newReorderBuffer(reorderWindow)
	}

	return f
}

func (f *forwarder) start(wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.run()
	}()
}

func (f *forwarder) flushRatePending(now time.Time) {
	if !f.ratePending {
		return
	}
	f.rates.recordBatch(now, f.rateSlot, f.rateBytes, f.rateFrames)
	f.rateBytes = 0
	f.rateFrames = 0
	f.ratePending = false
}

func (f *forwarder) recordRate(now time.Time, payloadBytes uint64, frameEnd bool) {
	slot := now.UnixNano() / int64(rateBucketDuration)
	if !f.ratePending {
		f.rateSlot = slot
		f.ratePending = true
	} else if slot != f.rateSlot {
		f.rates.recordBatch(now, f.rateSlot, f.rateBytes, f.rateFrames)
		f.rateSlot = slot
		f.rateBytes = 0
		f.rateFrames = 0
	}
	f.rateBytes += payloadBytes
	if frameEnd {
		f.rateFrames++
	}
}

func (w *slidingRateWindow) recordBatch(now time.Time, slot int64, payloadBytes, frames uint64) {
	w.mu.Lock()
	if w.firstAt.IsZero() {
		w.firstAt = now
	}
	idx := int(slot % int64(rateWindowBuckets))
	if idx < 0 {
		idx += rateWindowBuckets
	}
	if w.buckets[idx].slot != slot {
		w.buckets[idx] = rateBucket{slot: slot}
	}
	w.buckets[idx].payloadBytes += payloadBytes
	w.buckets[idx].frames += frames
	w.mu.Unlock()
}

func (f *forwarder) run() {
	buf := make([]byte, forwarderReadBuffer)
	for {
		now := time.Now()
		if now.After(f.nextDeadline) {
			if err := f.conn.SetReadDeadline(now.Add(forwarderReadDeadline)); err != nil {
				return
			}
			f.nextDeadline = now.Add(forwarderReadDeadline / 2)
		}
		n, _, err := f.conn.ReadFromUDP(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				flushNow := time.Now()
				f.flushRatePending(flushNow)
				f.flushReorderBuffer(flushNow)

				continue
			}

			f.flushRatePending(time.Now())
			return
		}
		f.handleRaw(buf[:n])
	}
}

func (f *forwarder) handleRaw(raw []byte) {
	// The reorder buffer keeps its own copy, so the packet can be reused unless it
	// is enabled; emit() and inspectH264() finish with it before the next read.
	packet := &f.packet
	if f.reorder != nil {
		packet = &rtp.Packet{}
	}
	if err := packet.Unmarshal(raw); err != nil {
		f.counters.parseErrors.Add(1)

		return
	}
	if packet.Version != 2 {
		f.counters.parseErrors.Add(1)

		return
	}

	now := time.Now()
	f.counters.packets.Add(1)
	f.counters.bytes.Add(uint64(len(raw)))
	f.counters.lastPacket.Store(now.UnixNano())

	if packet.PayloadType != f.expectedPT {
		f.counters.ptMismatch.Add(1)

		return
	}
	if f.kind == forwarderKindVideo {
		f.inspectH264(packet.Payload, now)
		if packet.Marker {
			f.counters.frames.Add(1)
		}
		f.recordRate(now, uint64(len(packet.Payload)), packet.Marker)
	} else {
		f.recordRate(now, uint64(len(packet.Payload)), false)
	}

	if f.reorder == nil {
		f.emit(packet)

		return
	}
	if f.reorderReset.Swap(false) {
		f.reorder.reset()
	}
	ready, forced := f.reorder.push(packet, now)
	f.emitReady(ready, forced)
}

func (f *forwarder) emitReady(packets []*rtp.Packet, forced bool) {
	if forced {
		f.counters.reordered.Add(uint64(len(packets)))
	}
	for _, packet := range packets {
		f.emit(packet)
	}
}

func (f *forwarder) flushReorderBuffer(now time.Time) {
	if f.reorder == nil {
		return
	}
	if f.reorderReset.Swap(false) {
		f.reorder.reset()
		return
	}
	ready, forced := f.reorder.flush(now)
	f.emitReady(ready, forced)
}

func (f *forwarder) emit(packet *rtp.Packet) {
	rebased := f.normalizer.apply(packet)
	if rebased {
		f.counters.rebases.Add(1)
		log.Debugf("webrtc: %s forwarder rebased RTP stream", f.kind)
	}
	// Copy legs already carry SPS/PPS on every keyframe because the copy RTP
	// output applies h264_mp4toannexb,dump_extra. Do not inject extra parameter
	// sets or renumber the sequence: renumbering hides packets that the loopback
	// socket lost, so the receiver assembles incomplete frames instead of asking
	// for a keyframe (green/partial pictures). Keeping the producer sequence
	// leaves gaps visible to the receiver's NACK/PLI logic.
	if err := f.track.WriteRTP(packet); err != nil {
		f.counters.writeErrors.Add(1)

		return
	}
	f.lastSeq.Store(uint32(packet.SequenceNumber))
	f.lastTS.Store(packet.Timestamp)
}

func (f *forwarder) markRestart() {
	f.normalizer.markRestart()
	f.reorderReset.Store(true)
	f.rates.reset()
}

func (f *forwarder) inspectH264(payload []byte, now time.Time) {
	hasIDR, sps, pps := inspectH264Payload(payload)
	if len(sps) > 0 || len(pps) > 0 {
		f.spsMu.Lock()
		if len(sps) > 0 && !bytes.Equal(f.sps, sps) {
			f.sps = append([]byte(nil), sps...)
		}
		if len(pps) > 0 && !bytes.Equal(f.pps, pps) {
			f.pps = append([]byte(nil), pps...)
		}
		f.spsMu.Unlock()
	}
	if hasIDR {
		f.counters.lastIDR.Store(now.UnixNano())
	}
}

func (f *forwarder) parameterSets() (sps, pps []byte) {
	f.spsMu.RLock()
	defer f.spsMu.RUnlock()

	return f.sps, f.pps
}

func (f *forwarder) stats() (packets, bytes uint64, parseErrors, ptMismatch, writeErrors, rebases uint64,
	lastSeq uint16, lastTS uint32, lastPacketAt time.Time,
) {
	packets = f.counters.packets.Load()
	bytes = f.counters.bytes.Load()
	parseErrors = f.counters.parseErrors.Load()
	ptMismatch = f.counters.ptMismatch.Load()
	writeErrors = f.counters.writeErrors.Load()
	rebases = f.counters.rebases.Load()
	lastSeq = uint16(f.lastSeq.Load()) //nolint:gosec // RTP sequence number is 16 bit
	lastTS = f.lastTS.Load()
	lastPacketAt = time.Unix(0, f.counters.lastPacket.Load())

	return
}

func (f *forwarder) lastIDRAt() time.Time {
	return time.Unix(0, f.counters.lastIDR.Load())
}

// MediaLeg is one WebRTC media leg: two loopback UDP sockets that Go owns and
// that FFmpeg writes RTP into, plus the forwarder goroutines that rewrite the
// counters and feed the shared Pion tracks. The sockets are bound before the
// leg is returned so the transcoder can put the URLs into the FFmpeg argv
// immediately; the forwarders are already reading when FFmpeg starts.
type MediaLeg struct {
	service *Service
	variant int
	cfg     models.WebRTCConfig
	// tracks is the published track set this leg feeds. Readiness compares it with
	// s.variants[variant]: a leg opened for a different publication must not admit
	// viewers, even at the same index.
	tracks *variantTracks
	// generation is the publication the sockets were opened for.
	generation uint64

	videoConn *net.UDPConn
	audioConn *net.UDPConn

	videoForwarder *forwarder
	audioForwarder *forwarder

	wg        sync.WaitGroup
	closeOnce sync.Once

	// copySourceProfile/copySourceLevel record the ingest source's H.264
	// profile (e.g. "constrained-high") and level (e.g. "5.1") for video-copy
	// legs so WHEP negotiation selects the source's profile family and
	// advertises a level high enough for the copied bitstream even when the
	// global transcode settings are lower (e.g. main / 4.2).
	copyLevelMu       sync.RWMutex
	copySourceProfile string
	copySourceLevel   string
}

// SetCopySourceFormat records the source H.264 profile and level for a copy leg.
func (l *MediaLeg) SetCopySourceFormat(profile, level string) {
	if l == nil {
		return
	}
	l.copyLevelMu.Lock()
	l.copySourceProfile = normalizeProfileName(profile)
	l.copySourceLevel = strings.TrimSpace(level)
	l.copyLevelMu.Unlock()
}

// SetCopySourceLevel records the source H.264 level for a copy media leg.
func (l *MediaLeg) SetCopySourceLevel(level string) {
	if l == nil {
		return
	}
	l.copyLevelMu.Lock()
	l.copySourceLevel = strings.TrimSpace(level)
	l.copyLevelMu.Unlock()
}

// copyProfile returns the H.264 profile label for a copy leg, preferring the
// configured source metadata and falling back to live SPS profile_idc.
func (l *MediaLeg) copyProfile() string {
	if l == nil {
		return ""
	}
	l.copyLevelMu.RLock()
	raw := l.copySourceProfile
	l.copyLevelMu.RUnlock()
	if raw != "" {
		return raw
	}
	if l.videoForwarder != nil {
		if sps, _ := l.videoForwarder.parameterSets(); len(sps) >= 4 {
			switch sps[1] {
			case 0x64:
				return h264ProfileHigh
			case 0x4d:
				return h264ProfileMain
			case 0x42:
				return h264ProfileConstrainedBaseline
			}
		}
	}

	return ""
}

// copyLevel returns the H.264 level (major*10+minor) that a copy leg requires
// in the WHEP answer SDP, preferring the configured source metadata and falling
// back to live SPS level_idc when available.
func (l *MediaLeg) copyLevel() (int, bool) {
	if l == nil {
		return 0, false
	}
	l.copyLevelMu.RLock()
	raw := l.copySourceLevel
	l.copyLevelMu.RUnlock()
	if parsed, ok := parseH264Level(raw); ok && parsed > 0 {
		return parsed, true
	}
	if l.videoForwarder != nil {
		if sps, _ := l.videoForwarder.parameterSets(); len(sps) >= 4 && sps[3] > 0 && int(sps[3]) <= browserSafeMaxLevel {
			return int(sps[3]), true
		}
	}

	return 0, false
}

// OpenMediaLeg binds the two loopback UDP sockets for one WebRTC variant and
// starts the forwarders. It replaces and closes any previous leg for the same
// variant index.
func (s *Service) OpenMediaLeg(variantIndex int, generation uint64) (*MediaLeg, error) {
	if !s.Enabled() {
		return nil, ErrDisabled
	}
	tracks, ok := s.variantFor(variantIndex)
	if !ok {
		return nil, fmt.Errorf("%w: %d", ErrVariantNotFound, variantIndex)
	}
	// generation is the publication the caller published; publishLeg re-checks it
	// together with the tracks once the sockets exist.

	cfg := s.Config()
	videoConn, err := listenLoopbackUDP()
	if err != nil {
		return nil, fmt.Errorf("bind webrtc video rtp socket: %w", err)
	}
	audioConn, err := listenLoopbackUDP()
	if err != nil {
		_ = videoConn.Close()

		return nil, fmt.Errorf("bind webrtc audio rtp socket: %w", err)
	}

	leg := &MediaLeg{
		service:    s,
		variant:    variantIndex,
		cfg:        cfg,
		tracks:     tracks,
		generation: generation,
		videoConn:  videoConn,
		audioConn:  audioConn,
	}

	fps := tracks.variant.FPS
	if fps <= 0 {
		fps = defaultVariantFPS
	}
	videoDelta := rtpClockRate / uint32(fps) //nolint:gosec // fps is a small positive int
	reorderWindow := time.Duration(cfg.RTPReorderBufferMs) * time.Millisecond

	leg.videoForwarder = newForwarder(forwarderKindVideo, videoConn, tracks.video,
		rtpClockRate, videoDelta, PayloadTypeVideo, reorderWindow)
	leg.audioForwarder = newForwarder("audio", audioConn, tracks.audio,
		opusClockRate, audioFrameSamples, PayloadTypeAudio, reorderWindow)

	// Start the forwarders before publishing the leg: CloseMediaLeg/Stop can
	// otherwise take the leg and run wg.Wait() before the goroutines are
	// tracked, leaking them against closed sockets.
	leg.videoForwarder.start(&leg.wg)
	leg.audioForwarder.start(&leg.wg)

	// Stop may have run between the Enabled() check and here; publishing the leg
	// then would leave two UDP sockets and two forwarder goroutines that nothing
	// ever closes.
	if !s.publishLeg(variantIndex, leg) {
		_ = leg.Close()

		return nil, ErrDisabled
	}

	log.Infof("webrtc: media leg for variant %d open (video %s, audio %s)",
		variantIndex, leg.VideoURL(), leg.AudioURL())

	return leg, nil
}

// CloseMediaLeg closes the loopback leg for a variant, if open.
func (s *Service) CloseMediaLeg(variantIndex int) error {
	s.mu.Lock()
	leg := s.legs[variantIndex]
	delete(s.legs, variantIndex)
	s.mu.Unlock()

	if leg == nil {
		return nil
	}

	return leg.Close()
}

// publishLeg registers a leg unless the service has stopped. It reports whether
// the leg was published; the caller must close it when it was not.
func (s *Service) publishLeg(variantIndex int, leg *MediaLeg) bool {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()

		return false
	}

	// The publication may have been replaced while the sockets were being bound. A
	// leg for tracks nobody publishes any more must not be adopted.
	if leg.generation != s.variantGeneration {
		s.mu.Unlock()

		return false
	}
	if current, ok := s.variants[variantIndex]; !ok || current != leg.tracks {
		s.mu.Unlock()

		return false
	}

	previous := s.legs[variantIndex]
	s.legs[variantIndex] = leg
	s.mu.Unlock()

	if previous != nil {
		_ = previous.Close()
	}

	return true
}

// VariantIndex returns the variant this leg feeds.
func (l *MediaLeg) VariantIndex() int { return l.variant }

// VideoURL is the FFmpeg RTP destination for the H.264 stream, ready to be
// placed in the transcoder argv next to -f rtp -payload_type 96.
func (l *MediaLeg) VideoURL() string {
	return fmt.Sprintf("rtp://%s:%d?pkt_size=%d", loopbackHost, l.VideoPort(), l.packetSize())
}

// AudioURL is the FFmpeg RTP destination for the Opus stream.
func (l *MediaLeg) AudioURL() string {
	return fmt.Sprintf("rtp://%s:%d?pkt_size=%d", loopbackHost, l.AudioPort(), l.packetSize())
}

func (l *MediaLeg) packetSize() int {
	if l.cfg.RTPPacketSize > 0 {
		return l.cfg.RTPPacketSize
	}

	return minRTCPPayload
}

// VideoPort is the local UDP port FFmpeg writes H.264 RTP to.
func (l *MediaLeg) VideoPort() int { return l.videoConn.LocalAddr().(*net.UDPAddr).Port }

// AudioPort is the local UDP port FFmpeg writes Opus RTP to.
func (l *MediaLeg) AudioPort() int { return l.audioConn.LocalAddr().(*net.UDPAddr).Port }

// MarkRestart tells the forwarders that the next RTP packets belong to a new
// FFmpeg process. The transcoder supervisor should call it before restarting a
// leg; the forwarders also detect restarts heuristically.
func (l *MediaLeg) MarkRestart() {
	l.videoForwarder.markRestart()
	l.audioForwarder.markRestart()
}

// Stats returns the health snapshot of the leg for the admin UI.
func (l *MediaLeg) Stats() MediaLegStats {
	if l.videoForwarder == nil || l.audioForwarder == nil {
		// A leg that never finished opening has nothing to report.
		return MediaLegStats{Variant: l.variant}
	}

	videoPackets, videoBytes, videoParseErrors, videoPTMismatch, videoWriteErrors, videoRebases,
		videoSeq, videoTS, videoLastPacket := l.videoForwarder.stats()
	audioPackets, audioBytes, audioParseErrors, audioPTMismatch, audioWriteErrors, audioRebases,
		audioSeq, audioTS, audioLastPacket := l.audioForwarder.stats()

	sps, pps := l.videoForwarder.parameterSets()
	now := time.Now()

	// Reordered packets are counted across both forwarders.
	reordered := l.videoForwarder.counters.reordered.Load() + l.audioForwarder.counters.reordered.Load()
	measuredFPS, measuredBitrateKbps := l.videoForwarder.rates.rates(now)
	_, measuredAudioBitrateKbps := l.audioForwarder.rates.rates(now)

	return MediaLegStats{
		Variant:               l.variant,
		VideoPackets:          videoPackets,
		AudioPackets:          audioPackets,
		VideoBytes:            videoBytes,
		AudioBytes:            audioBytes,
		ParseErrors:           videoParseErrors + audioParseErrors,
		PayloadTypeMismatches: videoPTMismatch + audioPTMismatch,
		WriteErrors:           videoWriteErrors + audioWriteErrors,
		RebaseCount:           videoRebases + audioRebases,
		ReorderedPackets:      reordered,
		MeasuredVideoFPS:      measuredFPS,
		VideoBitrateKbps:      measuredBitrateKbps,
		AudioBitrateKbps:      measuredAudioBitrateKbps,
		SPSSeen:               len(sps) > 0,
		PPSSeen:               len(pps) > 0,
		LastKeyframeAgeMs:     ageMillis(now, l.videoForwarder.lastIDRAt()),
		LastPacketAgeMs:       ageMillis(now, newest(videoLastPacket, audioLastPacket)),
		VideoLastSequence:     videoSeq,
		VideoLastTimestamp:    videoTS,
		AudioLastSequence:     audioSeq,
		AudioLastTimestamp:    audioTS,
	}
}

// Close closes both sockets (unblocking the forwarders) and waits for them.
func (l *MediaLeg) Close() error {
	l.closeOnce.Do(func() {
		// A leg that never finished opening has no service, sockets or forwarders.
		// Close is the failure path as well as the teardown path, so it tolerates them.
		if l.service != nil {
			l.service.forgetLeg(l.variant, l)
		}
		if l.videoConn != nil {
			_ = l.videoConn.Close()
		}
		if l.audioConn != nil {
			_ = l.audioConn.Close()
		}
		l.wg.Wait()
		log.Infof("webrtc: media leg for variant %d closed", l.variant)
	})

	return nil
}

func (s *Service) forgetLeg(variantIndex int, leg *MediaLeg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.legs[variantIndex] == leg {
		delete(s.legs, variantIndex)
	}
}

func listenLoopbackUDP() (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil, err
	}
	// FFmpeg writes a 1440p60 copy leg at ~1400 packets/s. The default 208 KiB
	// receive buffer is only ~100 ms of media, so a single scheduling hiccup
	// overflows it and the kernel silently drops packets (visible as
	// Udp.RcvbufErrors). Ask for a multi-second buffer; Linux clamps it to
	// net.core.rmem_max.
	if err := conn.SetReadBuffer(loopbackReadBufferBytes); err != nil {
		log.Warnf("webrtc: could not enlarge loopback RTP receive buffer: %v", err)
	}

	return conn, nil
}

func newest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}

func ageMillis(now, at time.Time) int64 {
	if at.IsZero() || at.UnixNano() == 0 {
		return -1
	}

	return now.Sub(at).Milliseconds()
}
