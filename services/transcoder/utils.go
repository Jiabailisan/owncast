package transcoder

import (
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/owncast/owncast/config"
	"github.com/owncast/owncast/utils"
)

var errorMap = map[string]string{
	"Unrecognized option 'vaapi_device'":        "you are likely trying to utilize a vaapi codec, but your version of ffmpeg or your hardware doesn't support it. change your codec to libx264 and restart your stream",
	"unable to open display":                    "your copy of ffmpeg is likely installed via snap packages. please uninstall and re-install via a non-snap method.  https://owncast.online/docs/troubleshooting/#misc-video-issues",
	"Failed to open file 'http://127.0.0.1":     "error transcoding. make sure your version of ffmpeg is compatible with your selected codec or is recent enough https://owncast.online/docs/codecs/",
	"can't configure encoder":                   "error with codec. if your copy of ffmpeg or your hardware does not support your selected codec you may need to select another",
	"Unable to parse option value":              "you are likely trying to utilize a specific codec, but your version of ffmpeg or your hardware doesn't support it. either fix your ffmpeg install or try changing your codec to libx264 and restart your stream",
	"OpenEncodeSessionEx failed: out of memory": "your NVIDIA gpu is limiting the number of concurrent stream qualities you can support. remove a stream output variant and try again.",
	"Cannot use rename on non file protocol, this may lead to races and temporary partial files": "",
	"No VA display found for device": "vaapi not enabled. either your copy of ffmpeg does not support it, your hardware does not support it, or you need to install additional drivers for your hardware.",
	"Could not find a valid device":  "your codec is either not supported or not configured properly",
	"H.264 bitstream error":          "transcoding content error playback issues may arise. you may want to use the default codec if you are not already.",
	"intel_enc_hw_context_init: Assertion 'encoder_context->mfc_context' failed": "if you are using Intel graphics you may be missing the i965-va-driver-shader drivers",
	`Unknown encoder 'h264_qsv'`:       "your copy of ffmpeg does not have support for Intel QuickSync encoding (h264_qsv). change the selected codec in your video settings",
	`Unknown encoder 'h264_vaapi'`:     "your copy of ffmpeg does not have support for VA-API encoding (h264_vaapi). change the selected codec in your video settings",
	`Unknown encoder 'h264_nvenc'`:     "your copy of ffmpeg does not have support for NVIDIA hardware encoding (h264_nvenc). change the selected codec in your video settings",
	`Unknown encoder 'h264_x264'`:      "your copy of ffmpeg does not have support for the default x264 codec (h264_x264). download a version of ffmpeg that supports this.",
	`Unrecognized option 'x264-params`: "your copy of ffmpeg does not have support for the default libx264 codec (h264_x264). download a version of ffmpeg that supports this.",
	`Failed to set value '/dev/dri/renderD128' for option 'vaapi_device': Invalid argument`: "failed to set va-api device to /dev/dri/renderD128. your system is likely not properly configured for va-api",
	`Stream map 'v:0' matches no streams`:                                                   "the stream provided looks to have no video included, it may be audio-only. owncast requires a video stream.",

	// Generic error for a codec
	"Unrecognized option": "error with codec. if your copy of ffmpeg or your hardware does not support your selected codec you may need to select another",
}

var ignoredErrors = []string{
	"Duplicated segment filename detected",
	"Error while opening encoder for output stream",
	"Unable to parse option value",
	"Last message repeated",
	"Option not found",
	"use of closed network connection",
	"URL read error: End of file",
	"upload playlist failed, will retry with a new http session",
	"VBV underflow",
	"Cannot use rename on non file protocol",
	"Device creation failed",
	"Error parsing global options",
	"maybe the hls segment duration will not precise",
	"Non-monotonous DTS in output",
	"frames duplicated",
	"To ignore this",
	"Driver does not support some wanted packed headers (wanted 0xd, found 0x1)",
	"Failed to allocate a vaapi/nv12 frame from a fixed pool of hardware frames.",
}

// Levels emitted by ffmpeg's "level" loglevel flag that are diagnostic
// output only, not problems to surface to the owncast log.
var quietLogLevels = []string{"[info]", "[verbose]", "[debug]", "[trace]"}

var (
	transcoderLogHexPtrRe     = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	transcoderLogTimestampRe  = regexp.MustCompile(`\b(dts|pts)\s*=\s*-?\d+`)
	transcoderLogRepeatWindow = 10 * time.Second
)

// classifyTranscoderMessage reports whether a transcoder stderr line represents
// a problem worth surfacing to the owncast log, along with whether FFmpeg tagged
// it as a warning (as opposed to error/fatal/panic). It returns the message with
// its level tag removed so errorMap/ignoredErrors substring matching stays exact.
func classifyTranscoderMessage(line string) (string, bool, bool) {
	var c transcoderLogClassifier
	return c.classify(line)
}

type transcoderLogLevel int

const (
	transcoderLogLevelNone transcoderLogLevel = iota
	transcoderLogLevelQuiet
	transcoderLogLevelWarning
	transcoderLogLevelError
)

// transcoderLogClassifier preserves FFmpeg's log level across multi-line
// messages whose continuation lines omit the "[warning]" / "[info]" prefix
// (e.g. "Consider increasing the value for the 'analyzeduration'...").
// It also tracks whether FFmpeg has locked onto the input stream ("Stream
// mapping:") so benign H.264 mid-GOP join messages emitted while waiting for
// the first SPS/PPS keyframe are kept in transcoder.log without spamming the
// admin error log.
type transcoderLogClassifier struct {
	lastLevel    transcoderLogLevel
	streamMapped bool
}

func isPreLockOnH264MidGOPNoise(message string) bool {
	if !strings.Contains(message, "[h264 @") {
		return false
	}
	if strings.Contains(message, "sps_id") && strings.Contains(message, "out of range") {
		return true
	}
	return strings.Contains(message, "non-existing PPS") ||
		strings.Contains(message, "no frame!") ||
		strings.Contains(message, "decode_slice_header error")
}

// isVerboseFilterFormatDump matches the multi-line pixel-format capability
// dump FFmpeg emits immediately after "Impossible to convert between the
// formats supported by the filter ...". Keeping the top-level error while
// dropping the multi-kilobyte format list keeps owncast.log readable (the full
// output is still written to transcoder.log).
func isVerboseFilterFormatDump(message string) bool {
	return strings.HasPrefix(message, "Link '") ||
		message == "  Pixel formats:" ||
		strings.HasPrefix(message, "    src: ") ||
		strings.HasPrefix(message, "    dst: ")
}

func (c *transcoderLogClassifier) classify(line string) (string, bool, bool) {
	if strings.Contains(line, "Stream mapping:") {
		c.streamMapped = true
	}
	for _, level := range quietLogLevels {
		if strings.Contains(line, level) {
			c.lastLevel = transcoderLogLevelQuiet
			return "", false, false
		}
	}
	if strings.Contains(line, "[warning] ") {
		c.lastLevel = transcoderLogLevelWarning
		return strings.Replace(line, "[warning] ", "", 1), true, true
	}
	for _, level := range []string{"[error] ", "[fatal] ", "[panic] "} {
		if strings.Contains(line, level) {
			c.lastLevel = transcoderLogLevelError
			cleaned := strings.Replace(line, level, "", 1)
			if level == "[error] " && isVerboseFilterFormatDump(cleaned) {
				return "", false, false
			}
			if !c.streamMapped && level == "[error] " && isPreLockOnH264MidGOPNoise(cleaned) {
				return "", false, false
			}
			return cleaned, false, true
		}
	}
	// Untagged line: inherit quiet only for indented continuation lines (e.g.
	// "  Metadata:", "  Duration:", "  Stream #0:0:"). Top-level untagged lines
	// from external libraries/drivers (e.g. errorMap assertions or x264/libva
	// errors) must still surface instead of being swallowed after an [info] line.
	switch c.lastLevel {
	case transcoderLogLevelQuiet:
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return "", false, false
		}
		return line, false, true
	case transcoderLogLevelWarning:
		return line, true, true
	default:
		return line, false, true
	}
}

// isEmptyInputEOFLine reports whether an FFmpeg stderr line indicates the
// inbound stream closed before delivering any decodable video frames, rather
// than a broken codec or incompatible FFmpeg build.
func isEmptyInputEOFLine(line string) bool {
	return strings.Contains(line, "Cannot determine format of input") ||
		strings.Contains(line, "Could not open encoder before EOF") ||
		strings.Contains(line, "Nothing was written into output file, because at least one of its streams received no packets")
}

// surfaceableTranscoderMessage reports whether a transcoder stderr line
// represents a problem worth surfacing to the owncast log.
func surfaceableTranscoderMessage(line string) (string, bool) {
	message, _, ok := classifyTranscoderMessage(line)
	return message, ok
}

// normalizeTranscoderLogKey strips per-instance pointer addresses and packet
// DTS/PTS numbers so alternating packet-loss messages deduplicate reliably.
func normalizeTranscoderLogKey(message string) string {
	key := transcoderLogHexPtrRe.ReplaceAllString(message, "0x*")
	key = transcoderLogTimestampRe.ReplaceAllString(key, "$1=*")
	return key
}

func (t *Transcoder) handleTranscoderMessage(message string) {
	t.handleTranscoderMessageWithLevel(message, false)
}

func (t *Transcoder) handleTranscoderMessageWithLevel(message string, isWarning bool) {
	log.Debugln(message)

	t.logMu.Lock()
	defer t.logMu.Unlock()

	// Ignore certain messages that we don't care about.
	for _, ignored := range ignoredErrors {
		if strings.Contains(message, ignored) {
			return
		}
	}

	// Convert specific transcoding messages to human-readable messages.
	matchedErrorMap := false
	for errPattern, displayMessage := range errorMap {
		if strings.Contains(message, errPattern) {
			message = displayMessage
			matchedErrorMap = true
			break
		}
	}

	if message == "" {
		return
	}

	// No good comes from a flood of repeated or alternating messages (e.g.
	// Packet corrupt / H.264 DPB warnings on every lost SRT packet).
	if message == t.lastLogMessage {
		return
	}
	now := time.Now()
	sig := normalizeTranscoderLogKey(message)
	if t.lastLogAt == nil {
		t.lastLogAt = make(map[string]time.Time)
	}
	if prev, ok := t.lastLogAt[sig]; ok && now.Sub(prev) < transcoderLogRepeatWindow {
		return
	}
	if len(t.lastLogAt) >= 128 {
		for k, ts := range t.lastLogAt {
			if now.Sub(ts) >= transcoderLogRepeatWindow {
				delete(t.lastLogAt, k)
			}
		}
	}
	t.lastLogAt[sig] = now

	if isWarning && !matchedErrorMap {
		log.Warn(message)
	} else {
		log.Error(message)
	}

	t.lastLogMessage = message
}

func (t *Transcoder) createVariantDirectories() {
	if t.rtpOnly || len(t.variants) == 0 {
		return
	}
	// Create private hls data dirs
	utils.CleanupDirectory(config.HLSStoragePath)
	if len(t.configRepository.GetStreamOutputVariants()) != 0 {
		for index := range t.configRepository.GetStreamOutputVariants() {
			if err := os.MkdirAll(path.Join(config.HLSStoragePath, strconv.Itoa(index)), 0o750); err != nil {
				log.Fatalln(err)
			}
		}
	} else {
		dir := path.Join(config.HLSStoragePath, strconv.Itoa(0))
		log.Traceln("Creating", dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			log.Fatalln(err)
		}
	}
	// The shared tee output writes one variant playlist per HLS muxer, so
	// ffmpeg no longer emits the master playlist; assemble it here.
	t.writeMasterPlaylist()
}
