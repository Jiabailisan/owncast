package rtmp

import (
	"io"
	"net"
	"strconv"
	"time"

	"github.com/nareix/joy5/av"
	"github.com/nareix/joy5/format/flv"
	"github.com/nareix/joy5/format/flv/flvio"
	"github.com/nareix/joy5/format/rtmp"
	log "github.com/sirupsen/logrus"

	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/services/ingest"
)

// Start binds the RTMP listener and runs the accept loop. Blocks until
// the listener returns. setStreamAsConnected is invoked once per
// authenticated connection; setBroadcaster is invoked when the inbound
// metadata tag arrives.
func (s *Service) Start(setStreamAsConnected func(ingest.Session), setBroadcaster func(ingest.Session, models.Broadcaster)) {
	s.setStreamAsConnected = setStreamAsConnected
	s.setBroadcaster = setBroadcaster

	bindAddr := s.configRepository.GetRTMPBindAddress()
	port := s.configRepository.GetRTMPPortNumber()
	listenAddress := net.JoinHostPort(bindAddr, strconv.Itoa(port))
	srv := rtmp.NewServer()
	lis, err := net.Listen("tcp", listenAddress)
	if err != nil {
		log.Fatal(err)
	}

	srv.LogEvent = func(c *rtmp.Conn, nc net.Conn, e int) {
		es := rtmp.EventString[e]
		log.Traceln("RTMP", nc.LocalAddr(), nc.RemoteAddr(), es)
	}

	srv.HandleConn = s.handleConn

	s.listenerMu.Lock()
	s.listener = lis
	s.rtmpServer = srv
	s.listenerMu.Unlock()

	if err := s.ReconfigureRTMPS(); err != nil {
		log.Errorf("RTMPS listener failed to start (plain RTMP on port %d continues): %v", port, err)
	}

	log.Tracef("RTMP server is listening for incoming stream on port: %d", port)

	for {
		nc, err := lis.Accept()
		if err != nil {
			if s.listenerClosed() {
				return
			}
			time.Sleep(time.Second)
			continue
		}
		go srv.HandleNetConn(nc)
	}
}

// Stop closes the RTMP and optional RTMPS listeners, ending their accept loops.
// The current session is force-disconnected separately via Disconnect.
func (s *Service) Stop() {
	s.listenerMu.Lock()
	listener := s.listener
	s.listener = nil
	rtmpsListener := s.rtmpsListener
	s.rtmpsListener = nil
	s.listenerMu.Unlock()

	if listener != nil {
		_ = listener.Close()
	}
	if rtmpsListener != nil {
		_ = rtmpsListener.Close()
	}
}

func (s *Service) listenerClosed() bool {
	s.listenerMu.Lock()
	defer s.listenerMu.Unlock()
	return s.listener == nil
}

// publisherTakeoverWait bounds how long a new publisher waits for the previous
// session to finish tearing down. A streamer who reconnects right after a drop
// arrives while the transcoder legs are still exiting; rejecting that connection
// made an immediate retry impossible.
const publisherTakeoverWait = 8 * time.Second

// waitForPreviousSession reports whether no other session is running, waiting for a
// short while for one that is already shutting down.
func (s *Service) waitForPreviousSession() bool {
	finished := func() bool {
		if s.sessions.Current() != nil {
			return false
		}

		return s.isOnline == nil || !s.isOnline()
	}

	if finished() {
		return true
	}

	deadline := time.Now().Add(publisherTakeoverWait)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if finished() {
			log.Infoln("previous stream finished; accepting the new publisher")

			return true
		}
	}

	return false
}

// handleConn is fired when an inbound RTMP connection takes place.
func (s *Service) handleConn(c *rtmp.Conn, nc net.Conn) {
	// Authenticate first: waiting before authentication let any anonymous
	// connection park a goroutine for the whole takeover window while a stream is
	// live.
	keyID, accessGranted := s.streamKeys.ValidateRTMPPath(c.URL.Path)
	if !accessGranted {
		log.Errorln("invalid streaming key; rejecting incoming stream from", nc.RemoteAddr().String())
		_ = nc.Close()
		return
	}

	// Preserve the historical single-publisher behavior: a second publisher cannot
	// overtake an existing stream.
	if !s.waitForPreviousSession() {
		log.Errorln("stream already running; can not overtake an existing stream from", nc.RemoteAddr().String())
		_ = nc.Close()
		return
	}

	rtmpOut, rtmpIn := io.Pipe()

	var session *session
	session = newSession(nc, rtmpOut, rtmpIn, keyID, func(error) {
		_ = nc.Close()
		_ = rtmpIn.Close()
		s.sessions.Release(session)
		s.clearCurrentSession(session)
	})

	// The metadata callback belongs to this connection and names its own session: it is
	// installed once the session exists, so a tag can never be attributed to a session a
	// later connection installed. A tag that arrives earlier is not buffered; RTMP sends
	// it with the publish, which is already authenticated.
	c.LogTagEvent = func(isRead bool, t flvio.Tag) {
		if t.Type == flvio.TAG_AMF0 {
			log.Tracef("%+v\n", t.DebugFields())
			s.setCurrentBroadcasterInfo(session, t, nc.RemoteAddr().String())
		}
	}

	// The stream key stays in the path; a title may follow it as a query parameter so the
	// same key field works for both protocols.
	session.SetStreamTitle(ingest.ParseStreamTitleFromQuery(c.URL.RawQuery))

	if err := s.sessions.TryAcquire(session); err != nil {
		log.Errorln("stream already running; can not overtake an existing stream from", nc.RemoteAddr().String())
		_ = nc.Close()
		_ = rtmpIn.Close()
		return
	}

	if !s.publishCurrentSession(session) {
		// The session already holds the publisher slot; closing it runs the close
		// callback, which releases the slot as well as the connection. Closing only
		// the sockets would leave the slot taken.
		session.Close(nil)
		return
	}
	session.startStatsSampler()
	log.Infoln("Inbound stream connected from", nc.RemoteAddr().String())

	// The connect callback plans the stream, and planning can wait briefly for
	// the FLV/H.264 inspector to decide the B-frame verdict. It must not run on
	// this goroutine: the only source of media bytes is the packet pump below, so
	// a synchronous callback would wait for data that cannot be produced until it
	// returns. The pump starts first, the plan runs beside it, and a refused
	// publish closes the session, which fails the next write and ends the pump.
	go s.setStreamAsConnected(session)

	w := flv.NewMuxer(rtmpIn)

	for {
		// If we don't get a readable packet in 10 seconds give up and disconnect.
		if err := nc.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			log.Debugln(err)
		}

		pkt, err := c.ReadPacket()

		// Broadcaster disconnected.
		if err == io.EOF {
			s.handleDisconnect(session)
			return
		}

		// Read timeout. Disconnect.
		if neterr, ok := err.(net.Error); ok && neterr.Timeout() {
			log.Debugln("Timeout reading the inbound stream from the broadcaster.  Assuming that they disconnected and ending the stream.")
			s.handleDisconnect(session)
			return
		}

		if err != nil {
			s.handleDisconnect(session)
			return
		}

		if err := writeFLVPacket(w, pkt); err != nil {
			log.Errorln("unable to write rtmp packet", err)
			s.handleDisconnect(session)
			return
		}

		// Inspect the tag after it is on its way to the media pipe: the probe is
		// passive, so a slow or confused inspection can never stall the stream.
		// The verdict is published from here as soon as the probe reaches it, so
		// a WebRTC copy decision does not wait for the next statistics tick.
		session.inspectPacket(pkt)
		session.publishSourceInfoIfDecided()
	}
}

func (s *Service) handleDisconnect(session *session) {
	if session == nil || session.IsClosed() {
		return
	}

	log.Infoln("Inbound stream disconnected.")
	session.Close(nil)
}

// Disconnect will force disconnect the current inbound RTMP connection.
func (s *Service) Disconnect() {
	session := s.currentSessionOrNil()
	if session == nil {
		return
	}

	log.Traceln("Inbound stream disconnect requested.")
	session.Close(errStreamDisconnectedByAdmin)
}

func (s *Service) publishCurrentSession(session *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session == nil || session.IsClosed() || s.sessions.Current() != session {
		return false
	}
	s.currentSession = session
	return true
}

func (s *Service) clearCurrentSession(session *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentSession == session {
		s.currentSession = nil
	}
}

func (s *Service) currentSessionOrNil() *session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentSession
}

// CurrentSession returns the live inbound session, if any.
func (s *Service) CurrentSession() ingest.Session {
	session := s.currentSessionOrNil()
	if session == nil {
		return nil
	}
	return session
}

// writeFLVPacket serializes an RTMP packet to the FLV pipe. joy5's ReadPacket
// leaves pkt.AAC nil, which makes flv.Muxer.WritePacket emit SoundType=0
// (mono, 0xAE) instead of the FLV-spec SoundType=1 (stereo, 0xAF) required for
// AAC. When a late-joining FLV branch starts with a spec-compliant 0xAF
// ContainerPrefix followed by 0xAE live tags, FFmpeg's flvdec sees a 2->1
// channel transition and attaches AV_PKT_DATA_PARAM_CHANGE side data that
// FFmpeg's native AAC decoder rejects. Emitting 0xAF consistently for all AAC
// tags satisfies the FLV spec and prevents spurious PARAM_CHANGE errors.
func writeFLVPacket(w *flv.Muxer, pkt av.Packet) error {
	switch pkt.Type {
	case av.AACDecoderConfig:
		return w.WriteTag(flvio.Tag{
			Type:          flvio.TAG_AUDIO,
			SoundFormat:   flvio.SOUND_AAC,
			SoundRate:     flvio.SOUND_44Khz,
			SoundSize:     flvio.SOUND_16BIT,
			SoundType:     flvio.SOUND_STEREO,
			AACPacketType: flvio.AAC_SEQHDR,
			Data:          pkt.Data,
		})
	case av.AAC:
		return w.WriteTag(flvio.Tag{
			Type:          flvio.TAG_AUDIO,
			SoundFormat:   flvio.SOUND_AAC,
			SoundRate:     flvio.SOUND_44Khz,
			SoundSize:     flvio.SOUND_16BIT,
			SoundType:     flvio.SOUND_STEREO,
			AACPacketType: flvio.AAC_RAW,
			Time:          uint32(flvio.TimeToTs(pkt.Time)),
			Data:          pkt.Data,
		})
	default:
		return w.WritePacket(pkt)
	}
}
