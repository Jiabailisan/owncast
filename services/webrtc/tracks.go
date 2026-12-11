package webrtc

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Variant is the WebRTC media description of one delivery variant. It mirrors
// the information the public config and the admin viewer table need; the
// transcoder plan builder is the source of the actual encoding parameters.
type Variant struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	FPS    int    `json:"fps,omitempty"`
}

// fanoutBinding holds the per-viewer RTP rewrite parameters for one track bind.
type fanoutBinding struct {
	id          string
	ssrc        webrtc.SSRC
	payloadType webrtc.PayloadType
	writeStream webrtc.TrackLocalWriter
}

// fanoutTrack implements webrtc.TrackLocal with two guarantees over Pion's
// TrackLocalStaticRTP:
//  1. Each viewer binding receives its own isolated rtp.Header copy (including
//     an isolated Extensions slice), so per-peer interceptors such as TWCC never
//     mutate another viewer's header extensions or NACK cache.
//  2. Active bindings are stored in a copy-on-write atomic snapshot so WriteRTP
//     never contends with viewer Bind/Unbind, and large viewer sets fan out
//     across CPU cores in parallel before returning.
type fanoutTrack struct {
	codec    webrtc.RTPCodecCapability
	id       string
	streamID string

	mu       sync.Mutex
	bindings []fanoutBinding
	snapshot atomic.Pointer[[]fanoutBinding]
}

var _ webrtc.TrackLocal = (*fanoutTrack)(nil)

func newFanoutTrack(codec webrtc.RTPCodecCapability, id, streamID string) *fanoutTrack {
	t := &fanoutTrack{
		codec:    codec,
		id:       id,
		streamID: streamID,
	}
	empty := make([]fanoutBinding, 0)
	t.snapshot.Store(&empty)
	return t
}

func (t *fanoutTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	// Delegate codec matching to a transient TrackLocalStaticRTP so Pion's exact
	// fuzzy codec matching rules apply without duplicating internal helpers.
	probe, err := webrtc.NewTrackLocalStaticRTP(t.codec, t.id, t.streamID)
	if err != nil {
		return webrtc.RTPCodecParameters{}, err
	}
	codec, err := probe.Bind(ctx)
	if err != nil {
		return webrtc.RTPCodecParameters{}, err
	}

	t.mu.Lock()
	t.bindings = append(t.bindings, fanoutBinding{
		id:          ctx.ID(),
		ssrc:        ctx.SSRC(),
		payloadType: codec.PayloadType,
		writeStream: ctx.WriteStream(),
	})
	copied := append([]fanoutBinding(nil), t.bindings...)
	t.snapshot.Store(&copied)
	t.mu.Unlock()

	return codec, nil
}

func (t *fanoutTrack) Unbind(ctx webrtc.TrackLocalContext) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	for i := range t.bindings {
		if t.bindings[i].id == ctx.ID() {
			t.bindings[i] = t.bindings[len(t.bindings)-1]
			t.bindings = t.bindings[:len(t.bindings)-1]
			copied := append([]fanoutBinding(nil), t.bindings...)
			t.snapshot.Store(&copied)
			return nil
		}
	}

	return webrtc.ErrUnbindFailed
}

func (t *fanoutTrack) ID() string                         { return t.id }
func (t *fanoutTrack) RID() string                        { return "" }
func (t *fanoutTrack) StreamID() string                   { return t.streamID }
func (t *fanoutTrack) Codec() webrtc.RTPCodecCapability   { return t.codec }
func (t *fanoutTrack) Kind() webrtc.RTPCodecType {
	switch {
	case strings.HasPrefix(t.codec.MimeType, "audio/"):
		return webrtc.RTPCodecTypeAudio
	case strings.HasPrefix(t.codec.MimeType, "video/"):
		return webrtc.RTPCodecTypeVideo
	default:
		return webrtc.RTPCodecType(0)
	}
}

// fanoutParallelThreshold is the viewer count from which WriteRTP fans out
// across goroutines, and fanoutMinShard the fewest bindings one goroutine
// handles. Sizing shards by viewers rather than by GOMAXPROCS keeps a mid-sized
// audience from paying for a goroutine per core on every RTP packet (about 1400
// per second for a 1440p60 video track), while a large audience still spreads
// its SRTP and socket writes across cores.
const (
	fanoutParallelThreshold = 16
	fanoutMinShard          = 8
)

func writeToBinding(b fanoutBinding, p *rtp.Packet) error {
	hdr := p.Header
	hdr.SSRC = uint32(b.ssrc)
	hdr.PayloadType = uint8(b.payloadType)
	if len(p.Header.Extensions) > 0 {
		hdr.Extensions = append([]rtp.Extension(nil), p.Header.Extensions...)
	} else {
		hdr.Extensions = nil
	}
	if p.PaddingSize != 0 && hdr.PaddingSize == 0 {
		hdr.PaddingSize = p.PaddingSize
	}
	_, err := b.writeStream.WriteRTP(&hdr, p.Payload)
	return err
}

func (t *fanoutTrack) WriteRTP(p *rtp.Packet) error {
	snap := t.snapshot.Load()
	if snap == nil || len(*snap) == 0 {
		return nil
	}
	bindings := *snap

	if len(bindings) < fanoutParallelThreshold {
		return writeShard(bindings, p)
	}

	shards := fanoutShardCount(len(bindings), runtime.GOMAXPROCS(0))
	chunkSize := (len(bindings) + shards - 1) / shards
	// One error slot per shard instead of a channel; the calling goroutine
	// writes the first shard itself, so only shards-1 goroutines start.
	errs := make([]error, shards)
	var wg sync.WaitGroup
	for shard := 1; shard < shards; shard++ {
		start := shard * chunkSize
		if start >= len(bindings) {
			break
		}
		end := min(start+chunkSize, len(bindings))
		wg.Add(1)
		go func(slot int, s []fanoutBinding) {
			defer wg.Done()
			errs[slot] = writeShard(s, p)
		}(shard, bindings[start:end])
	}
	errs[0] = writeShard(bindings[:min(chunkSize, len(bindings))], p)
	wg.Wait()

	return errors.Join(errs...)
}

// fanoutShardCount sizes the parallel fan-out: at least fanoutMinShard bindings
// per shard and never more shards than cores.
func fanoutShardCount(bindings, procs int) int {
	shards := bindings / fanoutMinShard
	if shards > procs {
		shards = procs
	}

	return max(shards, 1)
}

func writeShard(bindings []fanoutBinding, p *rtp.Packet) error {
	var writeErrs []error
	for _, b := range bindings {
		if err := writeToBinding(b, p); err != nil {
			writeErrs = append(writeErrs, err)
		}
	}

	return errors.Join(writeErrs...)
}

// variantTracks is the pair of shared tracks for one variant. Every viewer of
// the variant binds to these tracks; fanoutTrack isolates per-viewer RTP header
// extensions and rewrites SSRC and payload type per binding.
type variantTracks struct {
	variant  Variant
	h264Fmtp string
	video    *fanoutTrack
	audio    *fanoutTrack
}

func newVariantTracks(variant Variant, h264Fmtp string) (*variantTracks, error) {
	streamID := fmt.Sprintf("owncast-variant-%d", variant.Index)

	// Leave SDPFmtpLine unset on the shared RTP track so Pion binds it to
	// whichever H.264 profile family pruneOffer selected for this variant
	// (e.g. High for a passthrough copy leg, Main for a transcoded leg).
	video := newFanoutTrack(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeH264,
		ClockRate: rtpClockRate,
	}, "video", streamID)

	audio := newFanoutTrack(webrtc.RTPCodecCapability{
		MimeType:    webrtc.MimeTypeOpus,
		ClockRate:   opusClockRate,
		Channels:    opusChannels,
		SDPFmtpLine: canonicalOpusFmtp,
	}, "audio", streamID)

	return &variantTracks{variant: variant, h264Fmtp: h264Fmtp, video: video, audio: audio}, nil
}

// compatible reports whether an existing track set can be reused for a variant
// with the same delivery parameters. Reusing it keeps existing viewers
// connected across plan rebuilds for an unchanged stream.
func (vt *variantTracks) compatible(variant Variant, h264Fmtp string) bool {
	return vt.variant == variant && vt.h264Fmtp == h264Fmtp
}

func (vt *variantTracks) resolution() string {
	if vt.variant.Width > 0 && vt.variant.Height > 0 {
		return fmt.Sprintf("%dx%d", vt.variant.Width, vt.variant.Height)
	}

	return ""
}
