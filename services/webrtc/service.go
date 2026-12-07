package webrtc

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/owncast/owncast/models"
	"github.com/pion/webrtc/v4"
	log "github.com/sirupsen/logrus"
)

const (
	reservationTTL  = 10 * time.Second
	janitorInterval = 1 * time.Second
)

// Deps is the explicit dependency contract for the WebRTC delivery service.
// Everything is injected by main.go (the composition root); the service has no
// package-level state and no config-repository dependency of its own.
type Deps struct {
	// Config is the current persisted configuration snapshot.
	Config models.WebRTCConfig

	// ClientIP optionally resolves the signaling client address (rate limiting
	// and viewer records). When nil, RemoteAddr is used and X-Forwarded-For is
	// not trusted.
	ClientIP func(r *http.Request) string
}

// StatusSnapshot is the admin Configuration page status block for WebRTC.
type StatusSnapshot struct {
	Enabled        bool                  `json:"enabled"`
	Listening      string                `json:"listeningAddress,omitempty"`
	ActiveSessions int                   `json:"activeSessions"`
	Capacity       models.WebRTCCapacity `json:"capacity"`
	Warnings       []string              `json:"warnings"`
}

// Service owns WebRTC delivery: the Pion engine, WHEP sessions, capacity and
// the loopback media legs used by the transcoder. Construct it in main.go with
// New(Deps) and run it with Start; Stop tears everything down.
type Service struct {
	deps Deps

	// lifecycleMu serializes Start, Stop, and applyDeferredRestart so a
	// concurrent restart cannot overlap mux teardown or WaitGroup/janitor
	// handoff with a new Start.
	lifecycleMu sync.Mutex

	mu      sync.RWMutex
	cfg     models.WebRTCConfig
	started bool
	// appliedCfg is the configuration the running engine was built with. It differs
	// from cfg while a restart-service change is deferred, which is what makes the
	// pending state reportable instead of invisible.
	appliedCfg models.WebRTCConfig
	engine     *engine
	variants   map[int]*variantTracks
	legs       map[int]*MediaLeg

	capacity *capacityGate
	limiter  *signalingLimiter
	sessions *sessionRegistry
	// variantGeneration identifies the published variant set. DisableVariants only
	// acts on the generation the caller published.
	variantGeneration uint64

	runCtx      context.Context
	cancel      context.CancelFunc
	janitorDone chan struct{}
}

// New constructs an idle WebRTC service. Start must be called before the HTTP
// handler serves traffic.
func New(deps Deps) *Service {
	cfg := NormalizeConfig(deps.Config)

	return &Service{
		deps:     deps,
		cfg:      cfg,
		variants: map[int]*variantTracks{},
		legs:     map[int]*MediaLeg{},
		capacity: newCapacityGate(cfg.MaxViewers, cfg.MaxViewersPerIP, reservationTTL, time.Now),
		limiter:  newSignalingLimiter(cfg.SignalingRateLimit, time.Now),
		sessions: newSessionRegistry(),
	}
}

// Start validates the restart-service configuration and brings up the Pion
// engine, the mux sockets and the janitor. Restart-service settings apply only
// on restart: call Stop first, then Start.
func (s *Service) Start(ctx context.Context) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	return s.startLocked(ctx)
}

func (s *Service) startLocked(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		return nil
	}

	cfg := s.cfg
	if err := ValidateConfig(cfg); err != nil {
		return err
	}

	s.capacity.setLimits(cfg.MaxViewers, cfg.MaxViewersPerIP)
	s.limiter.setLimit(cfg.SignalingRateLimit)

	if cfg.Enabled {
		eng, err := newEngine(ctx, cfg)
		if err != nil {
			return err
		}
		s.engine = eng
		log.Infof("webrtc: delivery engine started (udpMode=%s networkTypes=%v)", cfg.UDPMode, cfg.NetworkTypes)
	} else {
		log.Infoln("webrtc: delivery disabled; WHEP endpoint will answer 503")
	}

	// Derive the janitor lifecycle context from context.Background(), NOT the
	// caller's bounded startup ctx (which applyDeferredRestart and admin restart
	// cancel via defer immediately after Start returns). Stop() cancels s.cancel.
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.runCtx = runCtx
	s.cancel = cancel
	s.janitorDone = done
	go s.janitor(runCtx, done)
	s.started = true
	s.appliedCfg = cfg

	return nil
}

// PendingRestartFields reports the restart-service settings that are saved but not
// running yet. The admin needs this because the saved configuration is applied to
// the service immediately while the engine keeps the old one until it restarts.
func (s *Service) PendingRestartFields() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.started {
		return nil
	}

	return RestartRequiredFields(s.appliedCfg, s.cfg)
}

// applyDeferredRestartIfIdle applies a deferred restart-service change, but only
// when no viewer is attached: a stream starting or finishing teardown is the
// safe moment, because no viewer exists and no active legs are disrupted.
func (s *Service) applyDeferredRestartIfIdle() {
	if len(s.PendingRestartFields()) == 0 {
		return
	}

	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	if len(s.PendingRestartFields()) == 0 {
		return
	}
	if s.sessions.len() != 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), deferredRestartTimeout)
	defer cancel()

	if err := s.stopLocked(ctx); err != nil {
		log.Warnln("webrtc: could not stop the engine to apply deferred settings:", err)

		return
	}

	if err := s.startLocked(ctx); err != nil {
		log.Errorln("webrtc: could not restart the engine to apply deferred settings:", err)

		return
	}

	log.Infoln("webrtc: applied the settings that were deferred while a stream was live")
}

// deferredRestartTimeout bounds the stop/start cycle that applies deferred settings.
const deferredRestartTimeout = 20 * time.Second

// Stop closes every session and leg, releases the mux sockets and waits for the
// service goroutines. The context bounds the wait.
func (s *Service) Stop(ctx context.Context) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	return s.stopLocked(ctx)
}

func (s *Service) stopLocked(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()

		return nil
	}
	s.started = false
	cancel := s.cancel
	janitorDone := s.janitorDone
	eng := s.engine
	s.engine = nil
	s.cancel = nil
	s.runCtx = nil
	s.janitorDone = nil
	sessions := s.sessions.drain()
	legs := s.takeLegsLocked()
	// The published variant set is only valid while media legs feed it. A restart
	// (for example saving a restart-service setting while live) closes the legs and
	// nothing re-opens them for the running stream, so keeping the variants
	// advertised made WHEP answer 201 with tracks that never deliver a frame - a
	// permanently black player that never fell back to HLS. Clearing them makes WHEP
	// refuse new sessions until the next stream publishes variants again.
	publishedVariants := len(s.variants)
	s.variants = nil
	s.mu.Unlock()

	if publishedVariants > 0 {
		log.Warnln("webrtc: delivery stopped; WebRTC viewer sessions resume on the next stream")
	}

	if cancel != nil {
		cancel()
	}
	for _, sess := range sessions {
		sess.close("service stopping")
		s.capacity.releaseSession(sess.id)
	}
	for _, leg := range legs {
		_ = leg.Close()
	}
	if eng != nil {
		eng.close()
	}

	if janitorDone == nil {
		return nil
	}

	select {
	case <-janitorDone:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("webrtc stop: %w", ctx.Err())
	}
}

// Enabled reports whether WebRTC delivery is currently enabled.
func (s *Service) Enabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.cfg.Enabled
}

// Config returns a copy of the current configuration snapshot.
func (s *Service) Config() models.WebRTCConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.cfg
}

// UpdateConfig applies the live settings immediately and returns the keys whose
// new values need a service restart. The caller (admin config handler) is
// responsible for actually restarting the service for those keys, and for
// surfacing the returned error as a validation failure.
func (s *Service) UpdateConfig(cfg models.WebRTCConfig) ([]string, error) {
	cfg = NormalizeConfig(cfg)
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}

	s.mu.Lock()
	oldCfg := s.cfg
	s.cfg = cfg
	s.capacity.setLimits(cfg.MaxViewers, cfg.MaxViewersPerIP)
	s.limiter.setLimit(cfg.SignalingRateLimit)
	s.mu.Unlock()

	pending := RestartRequiredFields(oldCfg, cfg)
	if len(pending) > 0 {
		log.Infof("webrtc: settings changed that require a service restart: %v", pending)
	}

	return pending, nil
}

// SetVariants rebuilds the per-variant track sets from the configured output
// variants. Track sets with unchanged delivery parameters are reused so
// existing viewers stay connected across plan rebuilds. Sessions and media legs
// attached to a removed or changed variant are closed.
func (s *Service) SetVariants(variants []models.StreamOutputVariant) (uint64, error) {
	if len(variants) > 0 {
		s.applyDeferredRestartIfIdle()
	}

	cfg := s.Config()
	h264Fmtp, err := canonicalH264Fmtp(cfg.H264Profile, cfg.H264Level)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	previous := s.variants
	next := make(map[int]*variantTracks, len(variants))
	changedVariants := make([]int, 0)
	for index := range variants {
		variant := variants[index]
		if !variant.WebRTCEnabled() {
			continue
		}
		meta := Variant{
			Index:  index,
			Name:   variant.GetName(),
			Width:  variant.ScaledWidth,
			Height: variant.ScaledHeight,
			FPS:    variant.GetFramerate(),
		}
		if existing, ok := previous[index]; ok && existing.compatible(meta, h264Fmtp) {
			next[index] = existing
			continue
		}
		tracks, trackErr := newVariantTracks(meta, h264Fmtp)
		if trackErr != nil {
			s.mu.Unlock()

			return 0, fmt.Errorf("webrtc: creating tracks for variant %d: %w", index, trackErr)
		}
		next[index] = tracks
		changedVariants = append(changedVariants, index)
	}
	for index := range previous {
		if _, ok := next[index]; !ok {
			changedVariants = append(changedVariants, index)
		}
	}
	s.variants = next
	s.variantGeneration++
	generation := s.variantGeneration
	// Detach the legs of changed variants under the same lock that replaced the
	// tracks, so a newer publication cannot adopt a leg we are about to close.
	detachedLegs := s.detachLegsLocked(changedVariants)
	// Sessions are snapshotted while the lock still guards s.variants: after the
	// unlock, DisableVariants may delete entries from the very map we published, and
	// reading it there raced with that write. Only the tracks this publication
	// retired are affected, so a session on a reused track set keeps playing.
	retiredSessions := s.retiredSessionsLocked(previous, next)
	s.mu.Unlock()

	for _, sess := range retiredSessions {
		s.dropSession(sess, "variant reconfigured")
	}
	for _, leg := range detachedLegs {
		if err := leg.Close(); err != nil {
			log.Warnf("webrtc: closing media leg for changed variant %d: %v", leg.VariantIndex(), err)
		}
	}

	if len(variants) == 0 {
		// Apply any deferred restart (e.g. disabling WebRTC while live) now that
		// retired viewer sessions and legs have been torn down.
		s.applyDeferredRestartIfIdle()
	}

	return generation, nil
}

// retiredSessionsLocked returns the sessions negotiated against track sets this
// publication replaced. The caller must hold s.mu, and must not read s.variants after
// unlocking: DisableVariants mutates it.
func (s *Service) retiredSessionsLocked(previous, next map[int]*variantTracks) []*session {
	retired := make(map[*variantTracks]struct{}, len(previous))
	for index, tracks := range previous {
		if next[index] != tracks {
			retired[tracks] = struct{}{}
		}
	}

	sessions := make([]*session, 0)
	for _, sess := range s.sessions.all() {
		if _, ok := retired[sess.variant]; ok {
			sessions = append(sessions, sess)
		}
	}

	return sessions
}

// registerSessionWithCapacity validates the negotiated tracks, takes the capacity
// slot and publishes the session in one critical section. A variant withdrawal
// mutates s.variants under the same lock, so it cannot land between the check and
// the registration, and a session can never be reachable without an active slot.
func (s *Service) registerSessionWithCapacity(sess *session, reservationID string) error {
	if sess == nil || sess.variant == nil {
		return ErrVariantNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Final readiness check: the tracks must still be the published ones and the leg
	// feeding them must still be installed, all under the lock that guards both.
	if current, ok := s.deliverableVariantLocked(sess.variant.variant.Index); !ok || current != sess.variant {
		return fmt.Errorf("%w: %d", ErrVariantNotFound, sess.variant.variant.Index)
	}
	if err := s.capacity.activate(reservationID, sess.id); err != nil {
		return err
	}
	s.sessions.add(sess)

	return nil
}

// DisableVariants removes published variants whose media leg could not be opened,
// so WHEP never offers a rendition it cannot deliver. The remaining variants keep
// their configured indices, an explicit request for a disabled one is answered
// with ErrVariantNotFound, and the default selection falls through to the lowest
// index that is still available.
func (s *Service) DisableVariants(generation uint64, indices []int) {
	if len(indices) == 0 {
		return
	}

	s.mu.Lock()
	if generation != s.variantGeneration {
		// A supervisor from an earlier stream must not withdraw the variants the
		// current stream published at the same indices.
		s.mu.Unlock()

		return
	}
	// Detach this publication's tracks and legs while the lock is held and close them
	// by object afterwards: a newer publication may adopt a different leg at the same
	// index in the meantime, and that one must survive.
	detachedTracks := make([]*variantTracks, 0, len(indices))
	detachedLegs := make([]*MediaLeg, 0, len(indices))
	for _, index := range indices {
		if tracks, ok := s.variants[index]; ok {
			detachedTracks = append(detachedTracks, tracks)
			delete(s.variants, index)
		}
		if leg, ok := s.legs[index]; ok {
			detachedLegs = append(detachedLegs, leg)
			delete(s.legs, index)
		}
	}
	s.mu.Unlock()

	// Sessions are matched by the track instance they were negotiated against.
	for _, sess := range s.sessions.all() {
		for _, tracks := range detachedTracks {
			if sess.variant == tracks {
				s.dropSession(sess, "media leg unavailable")

				break
			}
		}
	}
	for _, leg := range detachedLegs {
		if err := leg.Close(); err != nil {
			log.Debugf("webrtc: closing withdrawn media leg for variant %d: %v", leg.VariantIndex(), err)
		}
	}
}

// detachLegsLocked removes the legs of the given indices and returns them so the
// caller can close them after unlocking. The caller must hold s.mu.
func (s *Service) detachLegsLocked(indices []int) []*MediaLeg {
	legs := make([]*MediaLeg, 0, len(indices))
	for _, index := range indices {
		if leg, ok := s.legs[index]; ok {
			legs = append(legs, leg)
			delete(s.legs, index)
		}
	}

	return legs
}

// deliverableVariant reports whether a variant is published and fed by the leg that
// belongs to that same publication.
func (s *Service) deliverableVariant(index int) (*variantTracks, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.deliverableVariantLocked(index)
}

func (s *Service) deliverableVariantLocked(index int) (*variantTracks, bool) {
	tracks, ok := s.variants[index]
	if !ok {
		return nil, false
	}
	leg, ok := s.legs[index]
	if !ok || leg == nil || leg.tracks != tracks {
		return nil, false
	}

	return tracks, true
}

// VariantGeneration identifies the current set of published variants. A caller
// captures it when it publishes and hands it back to DisableVariants, so cleanup
// from a finished stream cannot withdraw a later stream's variants.
func (s *Service) VariantGeneration() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.variantGeneration
}

// Variants returns the WebRTC-enabled variants in index order.
func (s *Service) Variants() []Variant {
	s.mu.RLock()
	defer s.mu.RUnlock()

	indices := make([]int, 0, len(s.variants))
	for index := range s.variants {
		indices = append(indices, index)
	}
	slices.Sort(indices)

	out := make([]Variant, 0, len(indices))
	for _, index := range indices {
		out = append(out, s.variants[index].variant)
	}

	return out
}

// Handler returns the WHEP HTTP handler. Mount it at /webrtc/ (the handler
// expects the /webrtc prefix and also tolerates a stripped prefix).
func (s *Service) Handler() http.Handler {
	return newWHEPHandler(s)
}

// ViewerCount returns the number of active WebRTC viewers.
func (s *Service) ViewerCount() int {
	return s.sessions.len()
}

// LiveViewers maps the WebRTC viewer registry onto the admin viewer rows.
func (s *Service) LiveViewers() []models.LiveViewer {
	now := time.Now()
	sessions := s.sessions.all()
	rows := make([]models.LiveViewer, 0, len(sessions))
	// Resolve the measured fps once per variant instead of once per session.
	fpsByVariant := map[int]*float64{}
	for _, sess := range sessions {
		snapshot := sess.snapshot(now)
		serverMeasuredFPS, resolved := fpsByVariant[snapshot.Variant]
		if !resolved {
			if leg := s.mediaLeg(snapshot.Variant); leg != nil {
				if measured := leg.Stats().MeasuredVideoFPS; measured > 0 {
					serverMeasuredFPS = &measured
				}
			}
			fpsByVariant[snapshot.Variant] = serverMeasuredFPS
		}
		row := liveViewerRow(snapshot, serverMeasuredFPS)
		// The session knows which rendition it is being served, so the table can
		// name it instead of showing the player's vague "auto".
		row.Quality = s.variantName(snapshot.Variant)
		rows = append(rows, row)
	}

	return rows
}

// variantName returns the configured name of a variant, or an empty string when
// the variant is unknown.
func (s *Service) variantName(variantIndex int) string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if tracks, ok := s.variants[variantIndex]; ok {
		return tracks.variant.Name
	}

	return ""
}

// liveViewerRow maps one WebRTC viewer snapshot to an admin row. Validated
// client measurements take precedence for the fields the operator sees
// (bitrate, resolution, fps, packet loss); server measurements are the
// fallback. The row is only labelled "client" when a client value was
// actually used, so a report that failed validation cannot mislabel
// server-derived values as player-reported.
func liveViewerRow(snapshot ViewerSnapshot, serverMeasuredFPS *float64) models.LiveViewer {
	row := models.LiveViewer{
		ClientID:        snapshot.ClientID,
		IPAddress:       snapshot.IPAddress,
		UserAgent:       snapshot.UserAgent,
		Protocol:        "webrtc",
		ICETransport:    snapshot.ICETransport,
		BitrateKbps:     snapshot.BitrateKbps,
		Resolution:      snapshot.Resolution,
		PacketLossPct:   snapshot.PacketLossPct,
		JitterMs:        snapshot.JitterMs,
		ConnectedAt:     snapshot.ConnectedAt,
		DurationSeconds: snapshot.DurationSeconds,
		// The rendition is negotiated by the server, so it is the quality the viewer
		// is actually consuming.
		Quality: snapshot.VariantName,
		Source:  string(models.PlaybackSourceServer),
	}

	client := snapshot.Client
	usedClientValue := false
	if client != nil {
		if validClientResolution(client.DecodedWidth, client.DecodedHeight) {
			row.Resolution = fmt.Sprintf("%dx%d", client.DecodedWidth, client.DecodedHeight)
			usedClientValue = true
		}
		if validClientFPS(client.FPS) {
			clientFPS := client.FPS
			row.FPS = &clientFPS
			usedClientValue = true
		}
		if client.VideoBitrateKbps != nil && validClientBitrate(*client.VideoBitrateKbps) {
			clientBitrate := *client.VideoBitrateKbps
			row.BitrateKbps = &clientBitrate
			usedClientValue = true
		}
		if client.PacketLossPct != nil && validPacketLossPct(*client.PacketLossPct) {
			clientLoss := *client.PacketLossPct
			row.PacketLossPct = &clientLoss
			usedClientValue = true
		}
		// The buffer delay is measured only by the player, so it is the one latency
		// value a WebRTC row can show.
		if client.LatencyMs != nil && *client.LatencyMs >= 0 {
			bufferDelay := *client.LatencyMs
			row.LatencyMs = &bufferDelay
			usedClientValue = true
		}
		row.NameToken = client.NameToken
		// Server-detected candidate-pair transport wins; the client can only
		// supply the fallback when the server could not detect it.
		if row.ICETransport == "" {
			row.ICETransport = client.Transport
		}
	}

	if row.FPS == nil && serverMeasuredFPS != nil {
		row.FPS = serverMeasuredFPS
	}
	if usedClientValue {
		row.Source = string(models.PlaybackSourceClient)
	}

	return row
}

// Capacity returns the viewer capacity counters for the admin API.
func (s *Service) Capacity() models.WebRTCCapacity {
	snapshot := s.capacity.snapshot()

	return models.WebRTCCapacity{
		Used:            snapshot.Used,
		Limit:           snapshot.Limit,
		Reserved:        snapshot.Reserved,
		MaxViewersPerIP: snapshot.MaxViewersPerIP,
		RejectedTotal:   snapshot.RejectedTotal,
	}
}

// Warnings returns the current non-fatal WebRTC configuration and runtime
// warnings for the admin UI.
func (s *Service) Warnings() []string {
	cfg := s.Config()
	warnings := Warnings(cfg)
	if !cfg.Enabled {
		return warnings
	}
	if len(s.Variants()) == 0 {
		warnings = append(warnings, "webrtc_no_variants: no output variant has WebRTC delivery enabled")
	}
	if !s.IsStarted() {
		warnings = append(warnings, "webrtc_not_started: the WebRTC service is not running")
	}

	if warnings == nil {
		// The API documents warnings as an array, so the healthy case has to be an
		// empty array rather than null.
		return []string{}
	}

	return warnings
}

// IsStarted reports whether the service lifecycle is running.
func (s *Service) IsStarted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.started
}

// Snapshot returns the admin Configuration page status block.
func (s *Service) Snapshot() StatusSnapshot {
	s.mu.RLock()
	cfg := s.cfg
	appliedCfg := s.appliedCfg
	engineActive := s.started && s.engine != nil
	s.mu.RUnlock()

	listening := ""
	if engineActive {
		listening = listeningAddress(appliedCfg)
	}

	return StatusSnapshot{
		Enabled:        cfg.Enabled,
		Listening:      listening,
		ActiveSessions: s.sessions.len(),
		Capacity:       s.Capacity(),
		Warnings:       s.Warnings(),
	}
}

// ApplyClientReport stores the optional browser-reported playback stats for a
// session. It returns false when the session does not exist (the public
// endpoint still answers 204 to avoid leaking session validity).
func (s *Service) ApplyClientReport(sessionID string, report ClientReport) bool {
	sess, ok := s.sessions.get(sessionID)
	if !ok {
		return false
	}
	sess.recordClientReport(report)

	return true
}

// MediaLegStats returns the media path health for a variant, if its leg is open.
func (s *Service) MediaLegStats(variantIndex int) (MediaLegStats, bool) {
	leg := s.mediaLeg(variantIndex)
	if leg == nil {
		return MediaLegStats{}, false
	}

	return leg.Stats(), true
}

func (s *Service) mediaLeg(variantIndex int) *MediaLeg {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.legs[variantIndex]
}

// janitor expires capacity reservations, prunes the rate limiter, closes idle
// sessions and periodically samples per-viewer statistics.
func (s *Service) janitor(ctx context.Context, done chan struct{}) {
	defer close(done)

	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()

	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			tick++
			s.capacity.expire(now)
			s.limiter.sweep()
			s.reapSessions(now)
			if tick%samplesPerStats == 0 {
				s.sampleStats(now)
			}
		}
	}
}

func (s *Service) reapSessions(now time.Time) {
	idleTimeout := time.Duration(s.Config().SessionIdleTimeoutSeconds) * time.Second
	for _, sess := range s.sessions.all() {
		if sess.isClosed() {
			s.dropSession(sess, "closed")

			continue
		}
		switch sess.pc.ConnectionState() {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			s.dropSession(sess, "peer connection "+sess.pc.ConnectionState().String())

			continue
		}
		if sess.idleFor(now) > idleTimeout {
			s.dropSession(sess, "idle timeout")
		}
	}
}

func (s *Service) dropSession(sess *session, reason string) {
	if removed := s.sessions.remove(sess.id); removed == nil {
		return
	}
	sess.close(reason)

	// Stop writes s.engine under the lock; read it the same way.
	s.mu.RLock()
	engine := s.engine
	s.mu.RUnlock()

	if engine != nil && sess.pc != nil {
		engine.release(sess.pc)
	}
	s.capacity.releaseSession(sess.id)
	log.Debugf("webrtc: dropped session %s (%s)", sess.id, reason)
}

// dropSessionByID is used by the DELETE handler.
func (s *Service) dropSessionByID(id, reason string) bool {
	sess, ok := s.sessions.get(id)
	if !ok {
		return false
	}
	s.dropSession(sess, reason)

	return true
}

func (s *Service) takeLegsLocked() []*MediaLeg {
	legs := make([]*MediaLeg, 0, len(s.legs))
	for index, leg := range s.legs {
		legs = append(legs, leg)
		delete(s.legs, index)
	}

	return legs
}

// variantFor returns the shared track set for a variant index.
func (s *Service) variantFor(index int) (*variantTracks, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tracks, ok := s.variants[index]

	return tracks, ok
}

// firstVariant returns the lowest WebRTC-enabled variant index.
func (s *Service) firstVariant() (int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	best := -1
	for index := range s.variants {
		if _, ok := s.deliverableVariantLocked(index); !ok {
			continue
		}
		if best == -1 || index < best {
			best = index
		}
	}

	return best, best != -1
}

func listeningAddress(cfg models.WebRTCConfig) string {
	if !cfg.Enabled {
		return ""
	}
	if cfg.UDPMode == udpModeRange {
		return fmt.Sprintf("udp://%s:%d-%d", cfg.BindAddress, cfg.UDPPortMin, cfg.UDPPortMax)
	}
	if cfg.TCPEnabled {
		return fmt.Sprintf("udp://%s:%d, tcp://%s:%d", cfg.BindAddress, cfg.UDPPort, cfg.BindAddress, cfg.TCPPort)
	}

	return fmt.Sprintf("udp://%s:%d", cfg.BindAddress, cfg.UDPPort)
}
