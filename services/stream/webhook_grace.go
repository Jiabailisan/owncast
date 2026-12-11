package stream

import (
	"time"

	"github.com/owncast/owncast/models"
)

// goOfflineWebhookGrace is how long STREAM_STOPPED waits after a broadcast ends.
// A publisher on a weak network that drops and reconnects inside this window
// keeps the subscribers' live state: no STREAM_STOPPED is sent and the new
// broadcast inherits the previous STREAM_STARTED, so webhook consumers never see
// a flap and never end up believing a live stream is offline.
var goOfflineWebhookGrace = 15 * time.Second

// pendingStoppedWebhook is a STREAM_STOPPED waiting out goOfflineWebhookGrace.
type pendingStoppedWebhook struct {
	timer *time.Timer
	title string
}

// scheduleStoppedWebhookLocked arms the delayed STREAM_STOPPED. The caller holds
// lifecycleMu.
func (s *Service) scheduleStoppedWebhookLocked(title string) {
	if s.webhooks == nil {
		return
	}
	if previous := s.pendingStoppedWebhook; previous != nil {
		// Not expected: a STOPPED is only scheduled for the announced epoch. Keep
		// the newest title and a single timer.
		previous.timer.Stop()
	}

	pending := &pendingStoppedWebhook{title: title}
	// The callback takes lifecycleMu, which the caller holds, so it cannot run
	// before pendingStoppedWebhook is published below.
	pending.timer = time.AfterFunc(goOfflineWebhookGrace, func() {
		s.firePendingStoppedWebhook(pending)
	})
	s.pendingStoppedWebhook = pending
}

// inheritPendingStoppedWebhookLocked cancels a STREAM_STOPPED still inside its
// grace window and hands the subscribers' live state to the new broadcast epoch.
// The caller holds lifecycleMu.
func (s *Service) inheritPendingStoppedWebhookLocked(epoch uint64) {
	pending := s.pendingStoppedWebhook
	if pending == nil {
		return
	}
	pending.timer.Stop()
	s.pendingStoppedWebhook = nil
	s.webhookStartedEpoch = epoch
}

// firePendingStoppedWebhook sends the STREAM_STOPPED when its grace window ran out
// without a reconnect. A pending entry that was cancelled or replaced meanwhile
// sends nothing.
func (s *Service) firePendingStoppedWebhook(pending *pendingStoppedWebhook) {
	s.lifecycleMu.Lock()
	if s.pendingStoppedWebhook != pending {
		s.lifecycleMu.Unlock()
		return
	}
	s.pendingStoppedWebhook = nil
	s.lifecycleMu.Unlock()

	s.webhooks.SendStreamStatusEvent(models.StreamStopped, pending.title)
}

// flushPendingStoppedWebhook delivers a STREAM_STOPPED that is still waiting, used
// on shutdown so the event is not lost with the process.
func (s *Service) flushPendingStoppedWebhook() {
	s.lifecycleMu.Lock()
	pending := s.pendingStoppedWebhook
	s.pendingStoppedWebhook = nil
	s.lifecycleMu.Unlock()

	if pending == nil {
		return
	}
	pending.timer.Stop()
	s.webhooks.SendStreamStatusEvent(models.StreamStopped, pending.title)
}
