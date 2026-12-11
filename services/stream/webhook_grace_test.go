package stream

import (
	"testing"
	"time"

	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/services/webhooks"
)

// newGraceTestService builds the minimum Service the webhook lifecycle needs.
func newGraceTestService(t *testing.T) (*Service, *recordingWebhookRepo) {
	t.Helper()
	origDelay, origDebounce, origGrace := goLiveNotificationDelay, goLiveNotificationDebounce, goOfflineWebhookGrace
	goLiveNotificationDelay = 30 * time.Millisecond
	goLiveNotificationDebounce = time.Hour
	goOfflineWebhookGrace = 60 * time.Millisecond
	t.Cleanup(func() {
		goLiveNotificationDelay, goLiveNotificationDebounce, goOfflineWebhookGrace = origDelay, origDebounce, origGrace
	})

	repo := &recordingWebhookRepo{}
	cfgRepo := titleConfigStub{}
	wh := webhooks.New(webhooks.Deps{
		GetStatus:         func() models.Status { return models.Status{} },
		ConfigRepository:  cfgRepo,
		WebhookRepository: repo,
	})
	wh.Start()

	return &Service{stats: &models.Stats{}, configRepository: cfgRepo, webhooks: wh}, repo
}

// goOnline mirrors the webhook part of setStreamAsConnected.
func goOnline(s *Service, id string) {
	s.statsMu.Lock()
	s.stats.StreamConnected = true
	s.broadcastEpoch++
	epoch := s.broadcastEpoch
	s.statsMu.Unlock()
	s.sessionMu.Lock()
	s.currentSession = newSourceInfoSession(id)
	s.sessionMu.Unlock()

	s.lifecycleMu.Lock()
	s.inheritPendingStoppedWebhookLocked(epoch)
	if s.onlineTimerCancelFunc != nil {
		s.onlineTimerCancelFunc()
	}
	s.onlineTimerCancelFunc = s.startLiveStreamNotificationsTimer(epoch)
	s.lifecycleMu.Unlock()
}

// goOffline mirrors the webhook part of applyStreamOffline.
func goOffline(s *Service) {
	s.statsMu.Lock()
	epoch := s.broadcastEpoch
	s.stats.StreamConnected = false
	s.statsMu.Unlock()

	s.lifecycleMu.Lock()
	if s.onlineTimerCancelFunc != nil {
		s.onlineTimerCancelFunc()
		s.onlineTimerCancelFunc = nil
	}
	if epoch != 0 && s.webhookStartedEpoch == epoch {
		s.webhookStartedEpoch = 0
		s.scheduleStoppedWebhookLocked("Test Stream")
	}
	s.lifecycleMu.Unlock()
}

func waitForEvents(t *testing.T, repo *recordingWebhookRepo, want int) []models.EventType {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := repo.snapshot(); len(got) >= want {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	return repo.snapshot()
}

func assertEvents(t *testing.T, got []models.EventType, want ...models.EventType) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
}

func TestStoppedWebhookReconnectInsideGraceSendsNothing(t *testing.T) {
	s, repo := newGraceTestService(t)

	goOnline(s, "first")
	assertEvents(t, waitForEvents(t, repo, 1), models.StreamStarted)

	// Drop and reconnect inside the grace window: no STOPPED, no second STARTED.
	goOffline(s)
	time.Sleep(10 * time.Millisecond)
	goOnline(s, "second")
	time.Sleep(150 * time.Millisecond)
	assertEvents(t, repo.snapshot(), models.StreamStarted)

	// The reconnected broadcast owns the announcement, so its end is reported.
	goOffline(s)
	assertEvents(t, waitForEvents(t, repo, 2), models.StreamStarted, models.StreamStopped)
}

func TestStartedWebhookResentAfterStoppedEvenInsideNotificationDebounce(t *testing.T) {
	s, repo := newGraceTestService(t)

	goOnline(s, "first")
	waitForEvents(t, repo, 1)
	goOffline(s)
	assertEvents(t, waitForEvents(t, repo, 2), models.StreamStarted, models.StreamStopped)

	// The notification debounce (one hour here) still suppresses push and
	// Fediverse messages, but subscribers were told the stream stopped, so they
	// must hear STREAM_STARTED again.
	goOnline(s, "second")
	assertEvents(t, waitForEvents(t, repo, 3), models.StreamStarted, models.StreamStopped, models.StreamStarted)
}

func TestFlushPendingStoppedWebhookOnShutdown(t *testing.T) {
	s, repo := newGraceTestService(t)
	goOfflineWebhookGrace = time.Hour

	goOnline(s, "first")
	waitForEvents(t, repo, 1)
	goOffline(s)
	s.flushPendingStoppedWebhook()
	assertEvents(t, waitForEvents(t, repo, 2), models.StreamStarted, models.StreamStopped)
}
