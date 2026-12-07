package transcoder

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/teris-io/shortid"

	"github.com/owncast/owncast/config"
	"github.com/owncast/owncast/logging"
	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/services/ingest"
	"github.com/owncast/owncast/utils"
)

// ffmpegFlagMap is the ffmpeg stream selection flag.
const ffmpegFlagMap = "-map"

// transcoderStdinDrainGrace bounds how long the stdin copy may stay parked after
// the child has exited before the source is closed underneath it. A normal end of
// input returns from the copy immediately, so the grace only applies to the case
// where the process died first.
const transcoderStdinDrainGrace = 2 * time.Second

type execInfo struct {
	binPath string
	command []string
}

func (e *execInfo) String() string {
	return e.binPath + " " + strings.Join(e.command, " ")
}

// Transcoder is a single instance of a video transcoder.
type Transcoder struct {
	codec Codec

	// sharedH264Profile is the profile used by the shared HLS/WebRTC encoder.
	sharedH264Profile string
	// sharedH264Level is the configured H.264 level ("auto" when unset). It only
	// affects the advertised CODECS attribute of the HLS master playlist.
	sharedH264Level string

	// Source stream metadata probed at ingest, used to populate accurate
	// RESOLUTION, FRAME-RATE, BANDWIDTH and CODECS attributes for HLS
	// passthrough variants in the master playlist, and to guard GPU-only decode
	// pipelines against software-decoded inputs.
	sourceWidth            int
	sourceHeight           int
	sourceVideoBitrateKbps int
	sourceFPS              float64
	sourceVideoCodec       string
	sourceVideoProfile     string
	sourceVideoLevel       string

	// cfg supplies runtime values (the HLS listener port discovered at
	// startup, the debug flag, the log directory) needed when building
	// the ffmpeg command line.
	cfg *config.Config

	// configRepository provides ffmpeg path, latency level, output variants,
	// and codec selection consulted at Start.
	configRepository models.EngineConfig

	stdin io.Reader

	// inputFormat describes the container arriving on stdin (FLV for RTMP,
	// MPEG-TS for SRT). Its ExtraArgs are emitted before -i pipe:0; they are
	// empty for RTMP so the default argv is byte-identical to before.
	inputFormat ingest.InputFormat

	// commandExecMu guards commandExec, which Stop reads while Start sets it.
	commandExecMu sync.Mutex
	// stopRequested records a Stop that arrived before the child existed.
	stopRequested bool
	// processReaped is set once the exit was observed or Wait returned, so Stop does
	// not signal a pid the kernel may already have reused.
	processReaped bool
	// pgidUnsafe is set when the process group identity could not be verified, so Stop
	// kills the process itself instead of signalling a raw PGID.
	pgidUnsafe bool
	// commandExec holds the live ffmpeg child process while the
	// transcoder is running. Set in Start, killed in Stop.
	commandExec *exec.Cmd

	// logMu guards lastLogMessage and lastLogAt. Held briefly while
	// handleTranscoderMessage decides whether to emit a deduped log line
	// from the stderr-scanner goroutine.
	logMu sync.RWMutex
	// lastLogMessage is the most recent stderr line surfaced to the
	// logger; used to suppress immediate repeats.
	lastLogMessage string
	// lastLogAt throttles alternating repetitive FFmpeg diagnostics (e.g.
	// Packet corrupt / H.264 DPB errors during SRT packet loss) per normalized
	// message signature so high packet loss cannot flood owncast.log.
	lastLogAt map[string]time.Time

	TranscoderCompleted     func(error)
	onMasterPlaylistWritten func(localFilePath string)
	playlistOutputPath      string
	ffmpegPath              string
	segmentIdentifier       string
	internalListenerPort    string
	internalListenerHost    string
	input                   string
	segmentOutputPath       string
	variants                []HLSVariant

	currentStreamOutputSettings []models.StreamOutputVariant
	currentLatencyLevel         models.LatencyLevel
	appendToStream              bool
	isEvent                     bool

	// rtpOutputs are the WebRTC media legs rendered after the HLS output in
	// the same ffmpeg process (shared process model). Empty for HLS-only
	// configurations, keeping the golden argv unchanged.
	rtpOutputs []RTPOutput

	// rtpOnly builds a WebRTC-only process: no HLS variants or output, only
	// the RTP legs. Used by the isolated process model so the HLS process argv
	// stays byte-identical while WebRTC gets its own decoder and input flags.
	rtpOnly bool

	// sourceVideoOnly reports that the ingest source carries no audio. A
	// video-only source must not get Opus outputs: "-map 0:a:0?" maps nothing,
	// and the tee muxer then fails the whole process with "Output file does not
	// contain any stream", which also stops HLS. The zero value (audio present)
	// keeps every existing argv unchanged.
	sourceVideoOnly bool

	// sharedMode is set while rendering the shared HLS+WebRTC tee output. It is
	// only used to decide the layout; the per-variant encoder constraints follow
	// HLSVariant.sharedEncode, because a variant that does not actually feed a
	// WebRTC leg must keep the plain HLS encode.
	sharedMode bool

	// state is the inspectable live-process state for the admin FFmpeg panel.
	state processState
}

// HLSVariant is a combination of settings that results in a single HLS stream.
type HLSVariant struct {
	audioBitrate string // The audio bitrate

	videoSize   VideoSize // Resizes the video via scaling
	index       int
	configIndex int // Original index in StreamOutputVariants before HLS-only filtering
	hasConfigID bool

	framerate    int // The output framerate
	videoBitrate int // The output bitrate

	cpuUsageLevel      int  // The amount of hardware to use for encoding a stream
	isVideoPassthrough bool // Override all settings and just copy the video stream

	isAudioPassthrough bool // Override all settings and just copy the audio stream

	// h264Profile is the shared HLS/WebRTC encoder profile (baseline, main or
	// high), copied from the WebRTC h264Profile setting so the encoded SPS and
	// the negotiated SDP profile agree.
	h264Profile string

	// sharedEncode marks a variant whose encode also feeds a WebRTC RTP leg. Only
	// such a variant is constrained to the WebRTC-compatible profile, no
	// B-frames and pinned rate control; a variant that no leg reuses keeps the
	// plain HLS encode.
	sharedEncode bool
}

// VideoSize is the scaled size of the video output.
type VideoSize struct {
	Width  int
	Height int
}

// For limiting the output bitrate
// https://trac.ffmpeg.org/wiki/Limiting%20the%20output%20bitrate
// https://developer.apple.com/documentation/http_live_streaming/about_apple_s_http_live_streaming_tools
// Adjust the max & buffer size until the output bitrate doesn't exceed the ~+10% that Apple's media validator
// complains about.

// getAllocatedVideoBitrate returns the video bitrate we allocate after making some room for audio.
// 192 is pretty average.
func (v *HLSVariant) getAllocatedVideoBitrate() int {
	return v.videoBitrate - models.VariantAudioRoomKbps
}

// getMaxVideoBitrate returns the maximum video bitrate we allow the encoder to support.
func (v *HLSVariant) getMaxVideoBitrate() int {
	allocated := v.getAllocatedVideoBitrate()

	return allocated + bitrateDeltaKbps(allocated)
}

// getMinVideoBitrate is the floor of the VBR window: a static scene may not
// collapse below it, which keeps the stream from looking starved.
func (v *HLSVariant) getMinVideoBitrate() int {
	allocated := v.getAllocatedVideoBitrate()
	minBitrate := allocated - bitrateDeltaKbps(allocated)
	if minBitrate < 100 {
		return 100
	}

	return minBitrate
}

// getBufferSize returns how often it checks the bitrate of encoded segments to see if it's too high/low.
func (v *HLSVariant) getBufferSize() int {
	return int(float64(v.getMaxVideoBitrate()))
}

// getString returns a WxH formatted getString for scaling video output.
func (v *VideoSize) getString() string {
	widthString := strconv.Itoa(v.Width)
	heightString := strconv.Itoa(v.Height)

	if widthString != "0" && heightString != "0" {
		return widthString + ":" + heightString
	} else if widthString != "0" {
		return widthString + ":-2"
	} else if heightString != "0" {
		return "-2:" + heightString
	}

	return ""
}

// Stop will stop the transcoder and kill the whole ffmpeg process group so no
// orphaned encoder or child process survives shutdown. It is safe to call
// multiple times and before Start.
func (t *Transcoder) Stop() {
	log.Traceln("Transcoder STOP requested.")

	// The whole signal operation runs under commandExecMu, the same lock Start takes
	// to publish the process and to retire it after Wait. A concurrent Stop can
	// therefore never take the reference out and signal it after the child was
	// reaped.
	t.commandExecMu.Lock()
	defer t.commandExecMu.Unlock()

	// Record the request even when there is no process yet: Start checks this after
	// cmd.Start and kills the child it just created.
	t.stopRequested = true

	cmd := t.commandExec
	if cmd == nil || t.processReaped {
		return
	}

	if t.pgidUnsafe {
		// The group identity could not be verified: kill the process itself, which
		// os.Process guards against a reaped pid, and accept that its descendants are
		// not signalled on this path.
		if err := cmd.Process.Kill(); err != nil {
			log.Debugln("transcoder stop (process only):", err)
		}

		return
	}

	if err := killProcessGroup(cmd); err != nil {
		log.Debugln("transcoder stop:", err)
	}
}

// Start will execute the transcoding process with the settings previously set.
func (t *Transcoder) Start(shouldLog bool) {
	flags := t.getFlags()
	if shouldLog {
		log.Infof("Processing video using codec %s with %d output qualities configured.", t.codec.DisplayName(), len(t.variants))
	}
	if !t.rtpOnly {
		t.createVariantDirectories()
	}
	command := flags.String()

	if t.cfg.EnableDebugFeatures {
		log.Println(command)
	}

	cmd := exec.Command(flags.binPath, flags.command...) // nolint: gosec
	configureProcessGroup(cmd)

	// The stdin pipe has to exist before Start, but it must not be fed until the
	// process does. Creating the copy first left a goroutine parked on a pipe whose
	// process never existed, and the pipe itself open, whenever start failed.
	stdinPipe, stdinErr := t.prepareStdinPipe(cmd)
	if stdinErr != nil {
		log.Errorln("transcoder: unable to open the ffmpeg stdin pipe:", stdinErr)
		t.finishWithError(stdinErr)

		return
	}

	var stdoutR, stdoutW, stderrR, stderrW *os.File

	// failStart closes everything created for this launch before reporting the
	// failure, so a start error cannot leak a pipe or a callback.
	failStart := func(err error, message string) {
		log.Errorln(message, err)
		if stdinPipe != nil {
			_ = stdinPipe.Close()
		}
		for _, f := range []*os.File{stdoutR, stdoutW, stderrR, stderrW} {
			if f != nil {
				_ = f.Close()
			}
		}
		t.finishWithError(err)
	}

	var err error
	stdoutR, stdoutW, err = os.Pipe()
	if err != nil {
		failStart(err, "transcoder: unable to capture ffmpeg progress output:")

		return
	}

	stderrR, stderrW, err = os.Pipe()
	if err != nil {
		failStart(err, "transcoder: unable to capture ffmpeg stderr:")

		return
	}

	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	// cmd is published only after Start: Stop reads cmd.Process, and exec writes it
	// while starting the child, so publishing early is a data race on that field.
	if err := cmd.Start(); err != nil {
		log.Errorln("Transcoder error. See", logging.GetTranscoderLogFilePath(t.cfg.LogDirectory), "for full output to debug.")
		failStart(err, "transcoder: ffmpeg failed to start:")

		return
	}
	// Close the parent's copies of the write ends immediately so stdoutR/stderrR
	// observe EOF as soon as ffmpeg exits, without os/exec.Wait racing readers.
	_ = stdoutW.Close()
	_ = stderrW.Close()

	t.publishProcess(cmd)

	var stdinDone <-chan struct{}
	if stdinPipe != nil {
		stdinDone = startStdinCopy(stdinPipe, t.stdin)
	}

	// Record the exact argv and process identity for the admin FFmpeg panel.
	argv := append([]string{flags.binPath}, flags.command...)
	t.recordStarted(argv, cmd.Process.Pid)

	// Live metrics for the FFmpeg panel: -progress lines (speed) plus /proc
	// CPU/RSS sampling and best-effort nvidia-smi GPU sampling for NVENC.
	sampler := t.startProcessSampler(cmd.Process.Pid)
	metrics := &t.state.metrics
	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		metrics.consumeProgress(stdoutR)
	}()

	transcoderLog := logging.GetTranscoderLogWriter(t.cfg.LogDirectory)
	fmt.Fprintf(transcoderLog, "ffmpeg started on %s\nCommand line:\n%s\n", time.Now().Format(time.RFC3339), command)

	var sawEmptyInputEOF atomic.Bool
	go func() {
		defer pipeWG.Done()
		var classifier transcoderLogClassifier
		scanner := bufio.NewScanner(stderrR)
		// Allow up to 1 MiB stderr lines (e.g. verbose publisher metadata) and
		// always drain the pipe if the scanner stops early so ffmpeg can never
		// deadlock writing to a full stderr pipe.
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			fmt.Fprintln(transcoderLog, line)
			if isEmptyInputEOFLine(line) {
				sawEmptyInputEOF.Store(true)
			}
			if message, isWarning, ok := classifier.classify(line); ok {
				t.handleTranscoderMessageWithLevel(message, isWarning)
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			log.WithError(scanErr).Warn("transcoder stderr scanner stopped; draining remaining output")
			_, _ = io.Copy(io.Discard, stderrR)
		}
	}()

	// Observe the exit without reaping it, so the process group identity stays valid
	// until the single Wait below reaps the child. Observation does not hold the lock
	// Stop signals under.
	observeErr := observeExitHook(cmd.Process.Pid)

	// Withdraw the signalable reference under that same lock, before the reap: a Stop
	// arriving now cannot signal a pid the kernel is about to reuse. When observation
	// failed the reference is withdrawn with the group path disabled, so Stop still
	// stops a running child through os.Process but never through a raw PGID.
	t.disarmSignalPath(cmd, observeErr == nil)

	err = cmd.Wait()

	// Drain stdout/stderr pipes after Wait (which does not close os.Pipe read
	// ends) so final FFmpeg diagnostics and sawEmptyInputEOF are always observed
	// before recordStopped, even when observeExitHook fails. Bound the drain so
	// a grandchild inheriting FDs cannot stall teardown indefinitely.
	pipesDrained := make(chan struct{})
	go func() {
		pipeWG.Wait()
		close(pipesDrained)
	}()
	drainTimer := time.NewTimer(2 * time.Second)
	select {
	case <-pipesDrained:
		drainTimer.Stop()
	case <-drainTimer.C:
		_ = stdoutR.Close()
		_ = stderrR.Close()
		<-pipesDrained
	}
	_ = stdoutR.Close()
	_ = stderrR.Close()

	sampler.Stop()

	// Retire the reference under the lock that guards signalling: from here on Stop
	// sees either no process or a reaped one and does not signal it.
	t.commandExecMu.Lock()
	stopped := t.stopRequested
	t.processReaped = true
	if t.commandExec == cmd {
		t.commandExec = nil
	}
	t.commandExecMu.Unlock()

	releaseStdinCopy(stdinDone, t.stdin)

	t.recordStopped()
	if t.TranscoderCompleted != nil {
		t.TranscoderCompleted(err)
	}

	// Only report a transcoding failure when FFmpeg exited unexpectedly. An
	// intentional Stop() sends SIGKILL and produces "signal: killed", which is
	// not a codec or FFmpeg compatibility failure. Likewise, an inbound stream
	// that disconnects before sending playable video frames causes FFmpeg to exit
	// on empty EOF rather than indicating a missing codec.
	if err != nil && !stopped {
		if sawEmptyInputEOF.Load() {
			log.Warnln("transcoder exited without output because the inbound stream ended before delivering playable video frames; see", logging.GetTranscoderLogFilePath(t.cfg.LogDirectory))
		} else {
			log.Errorln("transcoding error. look at", logging.GetTranscoderLogFilePath(t.cfg.LogDirectory), "to help debug. your copy of ffmpeg may not support your selected codec of", t.codec.Name(), "https://owncast.online/docs/codecs/")
		}
	}
}

// SetLatencyLevel will set the latency level for the instance of the transcoder.
func (t *Transcoder) SetLatencyLevel(level models.LatencyLevel) {
	t.currentLatencyLevel = level
}

// SetIsEvent will allow you to set a stream as an "event".
func (t *Transcoder) SetIsEvent(isEvent bool) {
	t.isEvent = isEvent
}

func (t *Transcoder) GetString() string {
	ffmpegFlags := t.getFlags()
	return ffmpegFlags.String()
}

func (t *Transcoder) getFlags() *execInfo {
	host := t.internalListenerHost
	if host == "" {
		host = "127.0.0.1"
	}
	localListenerAddress := "http://" + net.JoinHostPort(host, t.internalListenerPort)

	hlsOptionFlags := []string{
		"program_date_time",
		"independent_segments",
	}

	if t.appendToStream {
		hlsOptionFlags = append(hlsOptionFlags, "append_list")
	}

	t.state.mu.Lock()
	if t.segmentIdentifier == "" {
		t.segmentIdentifier = shortid.MustGenerate()
	}
	t.state.mu.Unlock()

	hlsEventString := make([]string, 0, 2)
	if t.isEvent {
		hlsEventString = append(hlsEventString, "-hls_playlist_type", "event")
	} else {
		// Don't let the transcoder close the playlist. We do it manually.
		hlsOptionFlags = append(hlsOptionFlags, "omit_endlist")
	}

	hlsOptionsString := make([]string, 0, len(hlsOptionFlags))
	if len(hlsOptionFlags) > 0 {
		hlsOptionsString = append(hlsOptionsString, "-hls_flags", strings.Join(hlsOptionFlags, "+"))
	}

	ffmpegFlags := make([]string, 0, 64)
	// level+info tags each stderr line with its log level so the scanner can
	// separate diagnostic output (kept in transcoder.log) from problems that
	// get surfaced to the owncast log.
	// -progress writes machine-readable key=value progress blocks (including
	// speed=) to stdout; the stderr scanner keeps handling human log lines.
	ffmpegFlags = append(ffmpegFlags, "-hide_banner", "-nostats", "-loglevel", "level+info", "-progress", "pipe:1")
	ffmpegFlags = append(ffmpegFlags, t.codec.GlobalFlags()...)
	if t.rtpOnly {
		// Isolated WebRTC process: bias input processing toward latency. The
		// HLS process keeps the original input flags, so HLS detection and the
		// golden argv are unaffected.
		ffmpegFlags = append(ffmpegFlags, []string{
			"-fflags", "+genpts+nobuffer",
			"-analyzeduration", "3000000",
			"-probesize", "4000000",
		}...)
	} else {
		ffmpegFlags = append(ffmpegFlags, []string{
			"-fflags", "+genpts", // Generate presentation time stamp if missing
			"-flags", "+cgop", // Force closed GOPs
		}...)
	}
	if t.rtpOnly {
		// The isolated WebRTC process reads a tee branch that starts mid-stream,
		// so it must be told the container: FLV is only self-describing at its
		// header and probing a mid-stream start fails with "Invalid data found".
		ffmpegFlags = append(ffmpegFlags, t.inputFormat.ExplicitArgs()...)
	} else {
		// Protocol-neutral input descriptor: empty for FLV (RTMP), "-f mpegts"
		// for SRT. Keeping RTMP's flags unchanged preserves the golden argv.
		ffmpegFlags = append(ffmpegFlags, t.inputFormat.ExtraArgs...)
	}
	ffmpegFlags = append(ffmpegFlags, "-i", t.input)

	// RTP-only process: the RTP legs are the whole command.
	if t.rtpOnly {
		ffmpegFlags = t.appendRTPOutputs(ffmpegFlags)

		return &execInfo{
			binPath: t.ffmpegPath,
			command: ffmpegFlags,
		}
	}

	// WebRTC-only configuration (all variants disabled HLS): emit only RTP legs
	// instead of an invalid empty HLS muxer.
	if len(t.variants) == 0 && len(t.rtpOutputs) > 0 {
		ffmpegFlags = t.appendRTPOutputs(ffmpegFlags)
		return &execInfo{
			binPath: t.ffmpegPath,
			command: ffmpegFlags,
		}
	}

	// Shared HLS + WebRTC tee output: each transcode variant is encoded once
	// and the same encoded stream feeds both HLS and the WebRTC RTP legs.
	if t.sharedOutputEnabled() {
		ffmpegFlags = append(ffmpegFlags, t.getSharedOutputFlags(localListenerAddress)...)
		return &execInfo{
			binPath: t.ffmpegPath,
			command: ffmpegFlags,
		}
	}

	ffmpegFlags = append(ffmpegFlags, t.getVariantsString()...)
	ffmpegFlags = append(ffmpegFlags, []string{
		// HLS Output
		"-f", "hls",

		"-hls_time", strconv.Itoa(t.currentLatencyLevel.SecondsPerSegment), // Length of each segment
		"-hls_list_size", strconv.Itoa(t.currentLatencyLevel.SegmentCount), // Max # in variant playlist
	}...)
	ffmpegFlags = append(ffmpegFlags, hlsOptionsString...)
	ffmpegFlags = append(ffmpegFlags, hlsEventString...)
	ffmpegFlags = append(ffmpegFlags, []string{
		"-segment_format_options", "mpegts_flags=mpegts_copyts=1",
	}...)
	ffmpegFlags = append(ffmpegFlags, t.codec.ExtraArguments()...)

	ffmpegFlags = append(ffmpegFlags, []string{
		// Video settings
		"-pix_fmt", t.codec.PixelFormat(),
	}...)
	// Disable scene change detection for creating segments, on the encoder that has the option.
	ffmpegFlags = append(ffmpegFlags, scThresholdFlags(t.codec)...)
	ffmpegFlags = append(ffmpegFlags, []string{
		// Filenames
		"-master_pl_name", "stream.m3u8",

		"-hls_segment_filename", localListenerAddress + "/%v/stream-" + t.segmentIdentifier + "-%d.ts", // Send HLS segments back to us over HTTP
		"-max_muxing_queue_size", "400", // Workaround for Too many packets error: https://trac.ffmpeg.org/ticket/6375?cversion=0

		"-method", "PUT", // HLS results sent back to us will be over PUTs

		localListenerAddress + "/%v/stream.m3u8", // Send HLS playlists back to us over HTTP
	}...)

	// Additional WebRTC RTP output legs (multi-output). Videos are separate
	// outputs; when every leg uses the same Opus settings, audio is encoded
	// once and fanned out with the tee muxer. The HLS argv above is untouched
	// when no legs are configured.
	ffmpegFlags = t.appendRTPOutputs(ffmpegFlags)

	return &execInfo{
		binPath: t.ffmpegPath,
		command: ffmpegFlags,
	}
}

// appendRTPOutputs renders the WebRTC video legs and then either one shared
// Opus audio output (tee) or per-leg audio outputs when settings differ.
func (t *Transcoder) appendRTPOutputs(flags []string) []string {
	for _, output := range t.rtpOutputs {
		flags = append(flags, t.rtpVideoOutputFlags(output)...)
	}
	if t.sourceVideoOnly {
		return flags
	}
	if shared := t.sharedRTPAudioFlags(t.rtpOutputs); shared != nil {
		return append(flags, shared...)
	}
	for _, output := range t.rtpOutputs {
		flags = append(flags, t.rtpAudioOutputFlags(output)...)
	}
	return flags
}

// SetSourceVideoOnly records that the ingest source carries no audio. Such a
// source gets no Opus outputs at all: an optional audio map that resolves to
// nothing makes the RTP/tee muxer fail the whole FFmpeg process.
func (t *Transcoder) SetSourceVideoOnly(videoOnly bool) { t.sourceVideoOnly = videoOnly }

// SetRTPOutputs configures the WebRTC RTP legs emitted by this ffmpeg process
// alongside the HLS output. Setting an empty slice preserves HLS-only argv.
func (t *Transcoder) SetRTPOutputs(outputs []RTPOutput) {
	t.rtpOutputs = outputs
}

// SetRTPOnly makes this process produce only the WebRTC RTP legs (isolated
// process model). The HLS variant/output sections are not rendered.
func (t *Transcoder) SetRTPOnly(rtpOnly bool) {
	t.rtpOnly = rtpOnly
}

// RTPOnly reports whether this process is a WebRTC-only process.
func (t *Transcoder) RTPOnly() bool { return t.rtpOnly }

// RTPOutputs returns the configured RTP legs.
func (t *Transcoder) RTPOutputs() []RTPOutput {
	return t.rtpOutputs
}

func getVariantFromConfigQuality(quality models.StreamOutputVariant, index int) HLSVariant {
	variant := HLSVariant{}
	variant.index = index
	variant.configIndex = index
	variant.hasConfigID = true
	variant.isAudioPassthrough = quality.IsAudioPassthrough
	variant.isVideoPassthrough = quality.IsVideoPassthrough

	// If no audio bitrate is specified then we pass through original audio
	if quality.AudioBitrate == 0 {
		variant.isAudioPassthrough = true
	} else if !variant.isAudioPassthrough {
		variant.SetAudioBitrate(strconv.Itoa(quality.AudioBitrate) + "k")
	}

	if quality.VideoBitrate == 0 {
		quality.VideoBitrate = 1200
	}

	// A passthrough variant is not encoded, but the master playlist still has to
	// declare what it costs. Leaving the bitrate at zero declared the most
	// expensive rendition as the cheapest one, so players on a constrained link
	// picked it first. This only affects the declaration, never the copied data.
	variant.SetVideoBitrate(quality.VideoBitrate)

	// If the video is being passed through then
	// don't continue to set video scaling/encoding options on the variant.
	if variant.isVideoPassthrough {
		return variant
	}

	// Set a default, reasonable preset if one is not provided.
	// "superfast" and "ultrafast" are generally not recommended since they look bad.
	// https://trac.ffmpeg.org/wiki/Encode/H.264
	variant.cpuUsageLevel = quality.CPUUsageLevel

	variant.SetVideoBitrate(quality.VideoBitrate)
	variant.SetVideoScalingWidth(quality.ScaledWidth)
	variant.SetVideoScalingHeight(quality.ScaledHeight)
	variant.SetVideoFramerate(quality.GetFramerate())

	return variant
}

// NewTranscoder will return a new Transcoder, populated by the config.
func NewTranscoder(cfg *config.Config, configRepository models.EngineConfig) *Transcoder {
	ffmpegPath := utils.ValidatedFfmpegPath(configRepository.GetFfMpegPath())

	transcoder := new(Transcoder)
	transcoder.cfg = cfg
	transcoder.configRepository = configRepository
	transcoder.ffmpegPath = ffmpegPath
	transcoder.segmentIdentifier = shortid.MustGenerate()
	transcoder.internalListenerPort = cfg.InternalHLSListenerPort
	transcoder.internalListenerHost = cfg.InternalHLSListenerHost

	transcoder.currentStreamOutputSettings = configRepository.GetStreamOutputVariants()
	transcoder.currentLatencyLevel = configRepository.GetStreamLatencyLevel()
	transcoder.codec = getCodecForFFmpeg(configRepository.GetVideoCodec(), ffmpegPath)
	transcoder.segmentOutputPath = config.HLSStoragePath
	transcoder.playlistOutputPath = config.HLSStoragePath

	transcoder.input = "pipe:0" // stdin
	transcoder.inputFormat = ingest.FLVInputFormat()

	// Only variants enabled for HLS are delivered over HLS (spec 4.4 output
	// mapping). HLS variant indices are renumbered sequentially among the
	// enabled variants because they index the FFmpeg output streams and
	// var_stream_map; WebRTC variant indices stay the configured positions.
	for index, quality := range transcoder.currentStreamOutputSettings {
		if !quality.HLSEnabled() {
			continue
		}
		variant := getVariantFromConfigQuality(quality, index)
		transcoder.AddVariant(variant)
	}

	return transcoder
}

// Uses `map` https://www.ffmpeg.org/ffmpeg-all.html#Stream-specifiers-1 https://www.ffmpeg.org/ffmpeg-all.html#Advanced-options
// minRateKbps returns the floor of this variant's rate window. In the shared
// process model the same encode feeds the WebRTC legs, which must stay pinned to
// their target, so the window collapses onto the allocated bitrate.
func (v *HLSVariant) minRateKbps() int {
	if v.sharedEncode {
		return v.getAllocatedVideoBitrate()
	}

	return v.getMinVideoBitrate()
}

// maxRateKbps returns the ceiling of this variant's rate window, pinned in the
// shared process model for the same reason as minRateKbps: x264 rejects
// nal-hrd=cbr unless the ceiling equals the bitrate, so a VBR window there only
// produced "CBR HRD requires constant bitrate" and no HRD at all.
func (v *HLSVariant) maxRateKbps() int {
	if v.sharedEncode {
		return v.getAllocatedVideoBitrate()
	}

	return v.getMaxVideoBitrate()
}

func (v *HLSVariant) getVariantString(t *Transcoder) []string {
	variantEncoderCommands := v.getVideoQualityString(t)
	variantEncoderCommands = append(variantEncoderCommands, v.getAudioQualityString()...)

	if (v.videoSize.Width != 0 || v.videoSize.Height != 0) && !v.isVideoPassthrough {
		// Order here matters, you must scale before changing hardware formats
		scaleFilter := v.getScalingString(t.codec.Scaler())
		if t.codec.Scaler() == "scale_cuda" {
			// Ensure 10-bit NVDEC frames (p010le) convert to 8-bit nv12 on GPU
			// before h264_nvenc, which rejects 10-bit H.264 encoding.
			scaleFilter += ":format=nv12"
		}
		filters := []string{
			scaleFilter,
		}
		if t.codec.ExtraFilters() != "" {
			filters = append(filters, t.codec.ExtraFilters())
		}
		if t.codec.Scaler() == "" {
			scalingAlgorithm := "bilinear"
			variantEncoderCommands = append(variantEncoderCommands, "-sws_flags", scalingAlgorithm)
		}
		variantEncoderCommands = append(variantEncoderCommands,
			"-filter:v:"+strconv.Itoa(v.index), strings.Join(filters, ","),
		)
	} else if !v.isVideoPassthrough {
		if t.codec.ExtraFilters() != "" {
			variantEncoderCommands = append(variantEncoderCommands, []string{
				"-filter:v:" + strconv.Itoa(v.index), t.codec.ExtraFilters(),
			}...)
		} else if t.codec.Scaler() == "scale_cuda" {
			variantEncoderCommands = append(variantEncoderCommands, []string{
				"-filter:v:" + strconv.Itoa(v.index), "scale_cuda=format=nv12",
			}...)
		}
	}

	preset := t.codec.GetPresetForLevel(v.cpuUsageLevel)
	if preset != "" {
		variantEncoderCommands = append(variantEncoderCommands, []string{
			ffmpegFlagPreset, preset,
		}...)
	}

	return variantEncoderCommands
}

// Get the command flags for the variants.
func (t *Transcoder) getVariantsString() []string {
	variantsCommandFlags := make([]string, 0, len(t.variants)*20)
	streamMap := make([]string, 0, len(t.variants))

	for _, variant := range t.variants {
		variantsCommandFlags = append(variantsCommandFlags, variant.getVariantString(t)...)
		if t.sourceVideoOnly {
			// A video-only source has no audio stream to map: declaring a:N in
			// var_stream_map fails the HLS muxer with "Unable to map stream at
			// a:N", which stopped the whole stream.
			streamMap = append(streamMap, fmt.Sprintf("v:%d", variant.index))

			continue
		}
		streamMap = append(streamMap, fmt.Sprintf("v:%d,a:%d", variant.index, variant.index))
	}
	variantsCommandFlags = append(variantsCommandFlags, "-var_stream_map", strings.Join(streamMap, " "))
	return variantsCommandFlags
}

// Video Scaling
// https://trac.ffmpeg.org/wiki/Scaling
// If we'd like to keep the aspect ratio, we need to specify only one component, either width or height.
// Some codecs require the size of width and height to be a multiple of n. You can achieve this by setting the width or height to -n.

// SetVideoScalingWidth will set the scaled video width of this variant.
func (v *HLSVariant) SetVideoScalingWidth(width int) {
	v.videoSize.Width = width
}

// SetVideoScalingHeight will set the scaled video height of this variant.
func (v *HLSVariant) SetVideoScalingHeight(height int) {
	v.videoSize.Height = height
}

func (v *HLSVariant) getScalingString(scaler string) string {
	if scaler == "" {
		scaler = "scale"
	}
	return fmt.Sprintf("%s=%s", scaler, v.videoSize.getString())
}

// Video Quality

// SetVideoBitrate will set the output bitrate of this variant's video.
func (v *HLSVariant) SetVideoBitrate(bitrate int) {
	v.videoBitrate = bitrate
}

func (v *HLSVariant) getVideoQualityString(t *Transcoder) []string {
	if v.isVideoPassthrough {
		args := []string{ffmpegFlagMap, "v:0", fmt.Sprintf("-c:v:%d", v.index), "copy"}

		// A copied stream carries no encoder settings, so the HLS muxer has no
		// bitrate to declare and falls back to a 1 Mbps default. The master playlist
		// then advertises the most expensive rendition as the cheapest, which makes
		// players pick it on any constrained link. Setting the codec metadata
		// bitrate changes nothing about the copied bitstream, only the declaration.
		if v.videoBitrate > 0 {
			args = append(args, fmt.Sprintf("-b:v:%d", v.index), fmt.Sprintf("%dk", v.videoBitrate))
		}

		return args
	}

	gop := v.framerate * t.currentLatencyLevel.SecondsPerSegment // force an i-frame every segment
	cmd := make([]string, 0, 20)
	cmd = append(
		cmd,
		ffmpegFlagMap, "v:0",
		fmt.Sprintf("-c:v:%d", v.index), t.codec.Name(), // Video codec used for this variant
		fmt.Sprintf("-b:v:%d", v.index), fmt.Sprintf("%dk", v.getAllocatedVideoBitrate()), // The average bitrate for this variant allowing space for audio
		fmt.Sprintf("-minrate:v:%d", v.index), fmt.Sprintf("%dk", v.minRateKbps()), // Floor of the VBR window, or the target when shared
		fmt.Sprintf("-maxrate:v:%d", v.index), fmt.Sprintf("%dk", v.maxRateKbps()), // The max bitrate allowed for this variant
		fmt.Sprintf("-g:v:%d", v.index), fmt.Sprintf("%d", gop), // Suggested interval where i-frames are encoded into the segments
		fmt.Sprintf("-keyint_min:v:%d", v.index), fmt.Sprintf("%d", gop), // minimum i-keyframe interval
		fmt.Sprintf("-r:v:%d", v.index), fmt.Sprintf("%d", v.framerate),
	)
	if v.sharedEncode {
		cmd = append(cmd, t.codec.SharedVariantFlags(v)...)
	} else {
		cmd = append(cmd, t.codec.VariantFlags(v)...)
	}

	return cmd
}

// SetVideoFramerate will set the output framerate of this variant's video.
func (v *HLSVariant) SetVideoFramerate(framerate int) {
	v.framerate = framerate
}

// SetCPUUsageLevel will set the hardware usage of this variant.
func (v *HLSVariant) SetCPUUsageLevel(level int) {
	v.cpuUsageLevel = level
}

// Audio Quality

// SetAudioBitrate will set the output framerate of this variant's audio.
func (v *HLSVariant) SetAudioBitrate(bitrate string) {
	v.audioBitrate = bitrate
}

func (v *HLSVariant) getAudioQualityString() []string {
	if v.isAudioPassthrough {
		return []string{
			ffmpegFlagMap, "a:0?", fmt.Sprintf("-c:a:%d", v.index), "copy",
		}
	}

	// libfdk_aac is not a part of every ffmpeg install, so use "aac" instead
	encoderCodec := "aac"
	return []string{
		ffmpegFlagMap, "a:0?",
		fmt.Sprintf("-c:a:%d", v.index), encoderCodec,
		fmt.Sprintf("-b:a:%d", v.index), v.audioBitrate,
	}
}

// AddVariant adds a new HLS variant to include in the output.
// SetSharedH264Profile sets the encoder profile used by shared HLS/WebRTC
// variants. Callers that know the WebRTC config invoke it after construction.
// SetSharedH264Level records the configured H.264 level for the master playlist
// CODECS attribute. "auto" (or empty) leaves the level to the encoder.
func (t *Transcoder) SetSharedH264Level(level string) {
	t.sharedH264Level = level
}

// normalizeSourceCodecName canonicalizes display/container codec labels
// (e.g. "H.264", "avc1", "H.265", "hev1") into lowercase short tokens.
func normalizeSourceCodecName(codec string) string {
	cleaned := strings.NewReplacer(".", "", " ", "", "-", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(codec)))
	switch cleaned {
	case "h264", "avc", "avc1":
		return "h264"
	case "h265", "hevc", "hev1", "hvc1":
		return "hevc"
	default:
		return cleaned
	}
}

// SetSourceCodec records the probed ingest video codec (e.g. "h264", "hevc",
// "av1") and downgrades GPU-only CUDA frame pipelines if the input codec or
// profile risks software-decode fallback (which cannot feed scale_cuda without
// hwupload_cuda).
func (t *Transcoder) SetSourceCodec(codec string) {
	t.sourceVideoCodec = normalizeSourceCodecName(codec)
	t.reconcileCudaScaleCompatibility()
}

func (t *Transcoder) reconcileCudaScaleCompatibility() {
	nvenc, ok := t.codec.(*NvencCodec)
	if !ok || !nvenc.cudaScale {
		return
	}
	// Known-safe NVDEC 8/10-bit codecs stay on GPU frames (scale_cuda converts
	// 10-bit p010le -> nv12). Non-H.264/HEVC codecs (e.g. AV1 on older GPUs,
	// VP8/VP9) or chroma/bit-depth profiles prone to SW decode fallback cannot
	// run -hwaccel_output_format cuda + scale_cuda safely.
	if t.sourceVideoCodec != "" && t.sourceVideoCodec != "h264" && t.sourceVideoCodec != "hevc" {
		t.codec = &NvencCodec{cudaScale: false}
		return
	}
	prof := strings.NewReplacer(":", "", "-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(t.sourceVideoProfile)))
	if (t.sourceVideoCodec == "h264" || t.sourceVideoCodec == "") &&
		(strings.Contains(prof, "10") && (t.sourceVideoCodec == "h264" || strings.Contains(prof, "high10")) ||
			strings.Contains(prof, "422") || strings.Contains(prof, "444")) {
		t.codec = &NvencCodec{cudaScale: false}
		return
	}
	if t.sourceVideoCodec == "hevc" && (strings.Contains(prof, "422") || strings.Contains(prof, "444") || strings.Contains(prof, "rext")) {
		t.codec = &NvencCodec{cudaScale: false}
	}
}

// SetSourceDetails records probed ingest stream metadata so HLS passthrough
// variants can declare their actual resolution, frame rate, bitrate and H.264
// profile/level in the master playlist.
func (t *Transcoder) SetSourceDetails(width, height, videoBitrateKbps int, fps float64, profile, level string) {
	t.sourceWidth = width
	t.sourceHeight = height
	t.sourceVideoBitrateKbps = videoBitrateKbps
	t.sourceFPS = fps
	t.sourceVideoProfile = profile
	t.sourceVideoLevel = level
	t.reconcileCudaScaleCompatibility()
}

// SetMasterPlaylistWrittenCallback registers a hook invoked after the shared
// tee output writes stream.m3u8 locally, so external storage / CDN rewrites run
// just as they do when FFmpeg uploads the master playlist via HTTP.
func (t *Transcoder) SetMasterPlaylistWrittenCallback(fn func(localFilePath string)) {
	t.onMasterPlaylistWritten = fn
}

func (t *Transcoder) SetSharedH264Profile(profile string) {
	t.sharedH264Profile = normalizeSharedH264Profile(profile)
	for index := range t.variants {
		t.variants[index].h264Profile = t.sharedH264Profile
	}
}

func (t *Transcoder) AddVariant(variant HLSVariant) {
	variant.index = len(t.variants)
	if variant.h264Profile == "" {
		variant.h264Profile = t.sharedH264Profile
	}
	t.variants = append(t.variants, variant)
}

// normalizeSharedH264Profile maps the browser-facing WebRTC profile labels to
// the encoder profile names used by libx264/NVENC, sharing the exact same
// mapping as RTP outputs so profile matching cannot drift.
func normalizeSharedH264Profile(profile string) string {
	return normalizeH264Profile(profile)
}

// SetInput sets the input stream on the filesystem.
func (t *Transcoder) SetInput(input string) {
	t.input = input
}

// prepareStdinPipe creates the child's stdin pipe when the transcoder has an input
// reader. It exists before Start but is not fed until the process is running.
func (t *Transcoder) prepareStdinPipe(cmd *exec.Cmd) (io.WriteCloser, error) {
	if t.stdin == nil {
		return nil, nil
	}

	return cmd.StdinPipe()
}

// observeExitHook is the exit observation used by Start. Tests replace it to exercise
// the fallback path where the observation fails.
var observeExitHook = observeExit

// disarmSignalPath withdraws the signalable reference for cmd under the lock Stop
// signals under. When the exit could not be observed the reference is kept and the
// raw PGID signal is disabled, so Stop falls back to killing the process itself.
func (t *Transcoder) disarmSignalPath(cmd *exec.Cmd, observed bool) {
	t.commandExecMu.Lock()
	defer t.commandExecMu.Unlock()

	if t.commandExec != cmd {
		return
	}

	if !observed {
		// The exit could not be observed, so the group identity is unverified: keep
		// the reference so Stop can still kill the process itself, and disable the raw
		// PGID signal. Wait retires the reference once it has reaped the child.
		t.pgidUnsafe = true

		return
	}

	t.commandExec = nil
	t.processReaped = true
}

// publishProcess records the started child and applies a Stop that arrived while it
// was starting. Publication and the stop check share one critical section, and both
// happen after Start, so Stop never reads cmd.Process while exec is writing it.
func (t *Transcoder) publishProcess(cmd *exec.Cmd) {
	t.commandExecMu.Lock()
	t.commandExec = cmd
	t.processReaped = false
	requested := t.stopRequested
	t.commandExecMu.Unlock()

	if !requested {
		return
	}
	if err := killProcessGroup(cmd); err != nil {
		log.Debugln("transcoder stop after start:", err)
	}
}

// startStdinCopy feeds an already-created stdin pipe from reader on its own
// goroutine and returns a channel closed when the copy finishes. It is called only
// after the process started, so a failed start never leaves the copy running.
//
// Handing the reader to exec.Cmd.Stdin instead makes Wait wait for the copy that
// os/exec starts itself, so a child that exits while the ingest side still holds
// the pipe open leaves Wait parked until more bytes arrive: the completion
// callback that tears the stream down never runs. Copying here keeps Wait tied to
// the process alone.
func startStdinCopy(stdin io.WriteCloser, reader io.Reader) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Drains normally when the ingest side closes the branch.
		_, _ = io.Copy(stdin, reader)
		_ = stdin.Close()
	}()

	return done
}

// releaseStdinCopy waits for the copy to drain. A normal end of input returns
// immediately; when the process died first the copy is parked in Read on a pipe
// the ingest side still owns, so the source is closed underneath it.
func releaseStdinCopy(done <-chan struct{}, reader io.Reader) {
	if done == nil {
		return
	}

	select {
	case <-done:
		return
	case <-time.After(transcoderStdinDrainGrace):
	}

	if closer, ok := reader.(io.Closer); ok {
		_ = closer.Close()
	}

	select {
	case <-done:
	case <-time.After(transcoderStdinDrainGrace):
		log.Debugln("transcoder: stdin copy still parked after the process exited")
	}
}

// SetStdin sets the Stdin of the ffmpeg command.
func (t *Transcoder) SetStdin(stdin io.Reader) {
	t.stdin = stdin
}

// SetInputFormat sets the descriptor of the container arriving on stdin.
// Callers should always set it for protocol-neutral ingest; the zero value
// behaves like the FLV/RTMP default.
func (t *Transcoder) SetInputFormat(format ingest.InputFormat) {
	t.inputFormat = format
}

// InputFormat returns the container descriptor this transcoder was configured
// with.
func (t *Transcoder) InputFormat() ingest.InputFormat {
	return t.inputFormat
}

// SetOutputPath sets the root directory that should include playlists and video segments.
func (t *Transcoder) SetOutputPath(output string) {
	t.segmentOutputPath = output
}

// SetIdentifier enables appending a unique identifier to segment file name.
func (t *Transcoder) SetIdentifier(output string) {
	t.state.mu.Lock()
	t.segmentIdentifier = output
	t.state.mu.Unlock()
}

// SetInternalHTTPPort will set the port to be used for internal communication.
func (t *Transcoder) SetInternalHTTPPort(port string) {
	t.internalListenerPort = port
}

// SetInternalHTTPHost sets the host the transcoder PUTs finished HLS output
// to. Defaults to 127.0.0.1 when unset.
func (t *Transcoder) SetInternalHTTPHost(host string) {
	t.internalListenerHost = host
}

// SetCodec will set the codec to be used for the transocder.
func (t *Transcoder) SetCodec(codecName string) {
	t.codec = getCodec(codecName)
}

// finishWithError reports a start failure to the stream lifecycle instead of
// crashing the server (previously this path panicked). The stream then goes
// offline with a logged error, which matches the explicit failure semantics in
// the specification.
func (t *Transcoder) finishWithError(err error) {
	t.recordStopped()
	if t.TranscoderCompleted != nil {
		t.TranscoderCompleted(err)
	}
}
