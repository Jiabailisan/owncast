package admin

// Appearance customization: custom player module and custom viewer frontend
// configuration, the custom-player load-error sink and the public WebRTC stats
// beacon (master spec 4.6, 7.3, 7.4; docs/architecture/api-contract.md 6-7).
//
// The precedence/validation logic itself lives in config/settings so the
// serving path, the public config API and this admin report share one source
// of truth.

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/owncast/owncast/config/settings"
	"github.com/owncast/owncast/metrics"
	"github.com/owncast/owncast/services/webrtc"
	"github.com/owncast/owncast/utils"
	webutils "github.com/owncast/owncast/webserver/utils"
)

const (
	customPlayerErrorBodyBytes = 4 << 10
	customPlayerErrorRateLimit = 10
	webrtcStatsRateLimit       = 240
	requestWindowDuration      = time.Minute
	// appearanceRateLimitSweepThreshold bounds the rate-limit map: past this many
	// tracked clients, expired windows are evicted on the next request.
	appearanceRateLimitSweepThreshold = 256
	// appearanceRateLimitSweepInterval spaces the sweeps so a burst of distinct
	// keys (one per IPv6 address is cheap) cannot turn every request into a
	// full map scan under the lock.
	appearanceRateLimitSweepInterval = requestWindowDuration / 4
	// appearanceRateLimitMaxKeys hard-bounds the map between sweeps; a new key
	// beyond it is refused. These are best-effort beacons, so refusing one is
	// harmless.
	appearanceRateLimitMaxKeys = 4096
	maxCustomPlayerErrorLength = 512
)

// requestWindow is a fixed one-minute request counter for one rate-limit key.
type requestWindow struct {
	windowStart time.Time
	count       int
}

// appearanceState owns the in-memory custom-player load-error sink and the
// small rate limiters for the two public appearance/metrics beacons. Nothing
// here is persisted and client IPs are only used as rate-limit map keys, never
// logged.
type appearanceState struct {
	mu sync.Mutex

	customPlayerError     string
	customPlayerErrorTime time.Time

	windows   map[string]requestWindow
	lastSweep time.Time
}

// newAppearanceState constructs the in-memory appearance beacon state.
func newAppearanceState() *appearanceState {
	return &appearanceState{windows: map[string]requestWindow{}}
}

// allow implements a fixed-window per-key rate limit.
func (s *appearanceState) allow(key string, limit int, now time.Time) bool {
	if key == "" {
		key = "unknown"
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// The map is keyed by client IP on endpoints anyone can hit, so entries for
	// addresses that never return would otherwise accumulate for the life of the
	// process. Drop expired windows once the map grows past a trivial size.
	if len(s.windows) >= appearanceRateLimitSweepThreshold && now.Sub(s.lastSweep) >= appearanceRateLimitSweepInterval {
		s.lastSweep = now
		for existingKey, existingWindow := range s.windows {
			if now.Sub(existingWindow.windowStart) >= requestWindowDuration {
				delete(s.windows, existingKey)
			}
		}
	}

	window := s.windows[key]
	if window.windowStart.IsZero() && len(s.windows) >= appearanceRateLimitMaxKeys {
		return false
	}
	if window.windowStart.IsZero() || now.Sub(window.windowStart) >= requestWindowDuration {
		s.windows[key] = requestWindow{windowStart: now, count: 1}
		return true
	}
	if window.count >= limit {
		return false
	}
	window.count++
	s.windows[key] = window
	return true
}

// recordCustomPlayerError stores the last reported custom-player load failure.
func (s *appearanceState) recordCustomPlayerError(message string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.customPlayerError = message
	s.customPlayerErrorTime = now
}

// loadCustomPlayerError returns the last reported failure, if any.
func (s *appearanceState) loadCustomPlayerError() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.customPlayerError, s.customPlayerErrorTime
}

// customPlayerLoadErrorReport is the last custom-player module load failure
// surfaced to the admin Appearance page.
type customPlayerLoadErrorReport struct {
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// appearanceAdminReport is the additive Appearance block of the admin config
// API: the computed active frontend mode plus path validation results.
type appearanceAdminReport struct {
	ActiveFrontend      string                       `json:"activeFrontend"`
	CustomPlayerPath    string                       `json:"customPlayerPath"`
	CustomFrontendDir   string                       `json:"customFrontendDir"`
	CustomPlayerValid   bool                         `json:"customPlayerValid"`
	CustomFrontendValid bool                         `json:"customFrontendValid"`
	CustomPlayerError   string                       `json:"customPlayerError,omitempty"`
	CustomFrontendError string                       `json:"customFrontendError,omitempty"`
	LoadError           *customPlayerLoadErrorReport `json:"customPlayerLoadError,omitempty"`
}

// appearanceReport computes the current appearance status.
func (a *Admin) appearanceReport() appearanceAdminReport {
	state := settings.ResolveAppearance(settings.AppearancePaths{
		CustomPlayerPath:  a.configRepository.GetCustomPlayerPath(),
		CustomFrontendDir: a.configRepository.GetCustomFrontendDir(),
	})
	report := appearanceAdminReport{
		ActiveFrontend:      string(state.Mode),
		CustomPlayerPath:    a.configRepository.GetCustomPlayerPath(),
		CustomFrontendDir:   a.configRepository.GetCustomFrontendDir(),
		CustomPlayerValid:   state.PlayerValid,
		CustomFrontendValid: state.FrontendValid,
		CustomPlayerError:   state.PlayerError,
		CustomFrontendError: state.FrontendError,
	}
	if a.appearance != nil {
		if message, at := a.appearance.loadCustomPlayerError(); message != "" {
			report.LoadError = &customPlayerLoadErrorReport{Message: message, At: at}
		}
	}
	return report
}

// sanitizeCustomPlayerErrorMessage makes a client-reported string safe to store
// and display: single line, no control characters, bounded length.
func sanitizeCustomPlayerErrorMessage(message string) string {
	message = strings.Map(func(character rune) rune {
		if character < 32 || character == 127 {
			return ' '
		}
		return character
	}, message)
	message = strings.TrimSpace(message)
	if len(message) > maxCustomPlayerErrorLength {
		message = message[:maxCustomPlayerErrorLength]
	}
	return message
}

// ReportCustomPlayerError records the last custom-player module load failure.
// Public and rate-limited; the payload has no client identifiers.
func (a *Admin) ReportCustomPlayerError(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	clientKey := utils.GetIPAddressFromRequest(r)
	if a.appearance != nil && !a.appearance.allow("custom-player-error:"+clientKey, customPlayerErrorRateLimit, time.Now()) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, customPlayerErrorBodyBytes))
	if err != nil {
		webutils.WriteSimpleResponse(w, false, "unable to read request body")
		return
	}
	var request struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		webutils.WriteSimpleResponse(w, false, "unable to parse error report")
		return
	}
	if a.appearance != nil {
		a.appearance.recordCustomPlayerError(sanitizeCustomPlayerErrorMessage(request.Message), time.Now())
	}

	w.WriteHeader(http.StatusNoContent)
}

// accessTokenHeader is the header the player sends its viewer access token in, so the
// token never appears in a request body or a log line.
const accessTokenHeader = "X-Owncast-Access-Token"

// accessTokenFromReportRequest reads the viewer access token from the header the
// player already uses for it, so the token never appears in the body or a log line.
func accessTokenFromReportRequest(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(accessTokenHeader))
}

// webrtcClientReportRequest is the public WebRTC stats beacon body.
type webrtcClientReportRequest struct {
	SessionID        string   `json:"sessionId"`
	DecodedWidth     int      `json:"decodedWidth"`
	DecodedHeight    int      `json:"decodedHeight"`
	FPS              float64  `json:"fps"`
	PacketsLost      int64    `json:"packetsLost"`
	PacketsReceived  int64    `json:"packetsReceived"`
	PacketLossPct    *float64 `json:"packetLossPct"`
	JitterMs         float64  `json:"jitterMs"`
	RoundTripTimeMs  float64  `json:"roundTripTimeMs"`
	Transport        string   `json:"transport"`
	VideoBitrateKbps *float64 `json:"videoBitrateKbps"`
	LatencyMs        *float64 `json:"latencyMs"`
}

// ReportWebRTCClientReport accepts the optional browser playback stats beacon
// and enriches the matching WebRTC viewer row. Unknown sessions are answered
// with 404 without revealing anything; client IPs are never logged.
func (a *Admin) ReportWebRTCClientReport(w http.ResponseWriter, r *http.Request) {
	if !requirePOST(w, r) {
		return
	}
	clientKey := utils.GetIPAddressFromRequest(r)
	if a.appearance != nil && !a.appearance.allow("webrtc-stats:"+clientKey, webrtcStatsRateLimit, time.Now()) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, customPlayerErrorBodyBytes))
	if err != nil {
		webutils.WriteSimpleResponse(w, false, "unable to read request body")
		return
	}
	request := webrtcClientReportRequest{}
	if err := json.Unmarshal(body, &request); err != nil || request.SessionID == "" {
		webutils.WriteSimpleResponse(w, false, "unable to parse WebRTC stats report")
		return
	}
	if a.webrtc == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	accepted := a.webrtc.ApplyClientReport(request.SessionID, webrtc.ClientReport{
		DecodedWidth:     request.DecodedWidth,
		DecodedHeight:    request.DecodedHeight,
		FPS:              request.FPS,
		PacketsLost:      request.PacketsLost,
		PacketsReceived:  request.PacketsReceived,
		PacketLossPct:    request.PacketLossPct,
		JitterMs:         request.JitterMs,
		RoundTripTimeMs:  request.RoundTripTimeMs,
		Transport:        request.Transport,
		VideoBitrateKbps: request.VideoBitrateKbps,
		LatencyMs:        request.LatencyMs,
		NameToken:        accessTokenFromReportRequest(r),
	})
	if !accepted {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Bridge WebRTC playback stats into the shared playback metrics service so
	// Stream Health and the admin health overview reflect WebRTC viewers too
	// (previously only HLS/CMCD clients populated metrics.Service).
	if a.metrics != nil {
		report := metrics.PlaybackReport{
			ClientID:       "webrtc:" + request.SessionID,
			ViewerID:       utils.GenerateClientIDFromRequest(r),
			HasErrorCount:  true,
			ClientReported: true,
			PlayerState:    "p",
		}
		if request.VideoBitrateKbps != nil && *request.VideoBitrateKbps > 0 {
			report.BandwidthKbps = *request.VideoBitrateKbps
		}
		if request.LatencyMs != nil && *request.LatencyMs > 0 {
			report.LatencySeconds = *request.LatencyMs / 1000.0
		}
		a.metrics.RegisterPlaybackReport(report)
	}

	w.WriteHeader(http.StatusNoContent)
}

// setAppearanceStringField is the shared shape of the appearance setters that take a
// single optional string: POST only, a string value, an optional validator when the
// value is not empty, then the repository write. The two setters below were the same
// fifty lines twice.
func (a *Admin) setAppearanceStringField(
	w http.ResponseWriter,
	r *http.Request,
	fieldName string,
	validate func(string) error,
	store func(string) error,
	successMessage string,
) {
	if !requirePOST(w, r) {
		return
	}
	configValue, ok := getValueFromRequest(w, r)
	if !ok {
		return
	}
	value, ok := valueAsStringOK(configValue.Value)
	if !ok {
		webutils.WriteSimpleResponse(w, false, fieldName+" must be a string")
		return
	}
	if value != "" && validate != nil {
		if err := validate(value); err != nil {
			webutils.WriteSimpleResponse(w, false, err.Error())
			return
		}
	}
	if err := store(value); err != nil {
		webutils.WriteSimpleResponse(w, false, err.Error())
		return
	}
	webutils.WriteSimpleResponse(w, true, successMessage)
}

// SetCustomPlayerPath validates, stores or clears the custom player module path.
func (a *Admin) SetCustomPlayerPath(w http.ResponseWriter, r *http.Request) {
	a.setAppearanceStringField(
		w, r, "custom player path",
		func(value string) error {
			_, err := settings.ValidatePlayerPath(value)
			return err
		},
		a.configRepository.SetCustomPlayerPath,
		"custom player path updated",
	)
}

// SetCustomFrontendDir validates, stores or clears the custom viewer frontend
// directory.
func (a *Admin) SetCustomFrontendDir(w http.ResponseWriter, r *http.Request) {
	a.setAppearanceStringField(
		w, r, "custom frontend directory",
		func(value string) error {
			_, err := settings.ValidateFrontendDir(value)
			return err
		},
		a.configRepository.SetCustomFrontendDir,
		"custom frontend directory updated",
	)
}
