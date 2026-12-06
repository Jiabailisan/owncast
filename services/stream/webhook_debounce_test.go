package stream

import (
	"sync"
	"testing"
	"time"

	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/persistence/webhookrepository"
	"github.com/owncast/owncast/services/webhooks"
)

type recordingWebhookRepo struct {
	webhookrepository.WebhookRepository
	mu     sync.Mutex
	events []models.EventType
}

func (r *recordingWebhookRepo) GetWebhooksForEvent(eventType models.EventType) []models.Webhook {
	r.mu.Lock()
	r.events = append(r.events, eventType)
	r.mu.Unlock()
	return nil
}

func (r *recordingWebhookRepo) snapshot() []models.EventType {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]models.EventType, len(r.events))
	copy(out, r.events)
	return out
}

type titleConfigStub struct {
	srtLatencyConfigStub
}

func (titleConfigStub) GetStreamTitle() string   { return "Test Stream" }
func (titleConfigStub) GetServerName() string    { return "Owncast" }
func (titleConfigStub) GetServerSummary() string { return "" }
func (titleConfigStub) GetServerURL() string     { return "https://live.example.com" }

func TestStreamStatusWebhookUsesGoLiveDelayAndDebounce(t *testing.T) {
	origDelay := goLiveNotificationDelay
	origDebounce := goLiveNotificationDebounce
	goLiveNotificationDelay = 40 * time.Millisecond
	goLiveNotificationDebounce = 200 * time.Millisecond
	t.Cleanup(func() {
		goLiveNotificationDelay = origDelay
		goLiveNotificationDebounce = origDebounce
	})

	repo := &recordingWebhookRepo{}
	cfgRepo := titleConfigStub{}
	wh := webhooks.New(webhooks.Deps{
		GetStatus:         func() models.Status { return models.Status{Online: true} },
		ConfigRepository:  cfgRepo,
		WebhookRepository: repo,
	})
	wh.Start()

	svc := &Service{
		stats:            &models.Stats{},
		configRepository: cfgRepo,
		webhooks:         wh,
	}

	// 1. Short flap (< goLiveNotificationDelay): neither STREAM_STARTED nor
	// STREAM_STOPPED should fire.
	sess1 := newSourceInfoSession("flap-1")
	svc.statsMu.Lock()
	svc.stats.StreamConnected = true
	svc.broadcastEpoch++
	epoch1 := svc.broadcastEpoch
	svc.statsMu.Unlock()
	svc.sessionMu.Lock()
	svc.currentSession = sess1
	svc.sessionMu.Unlock()

	cancel1 := svc.startLiveStreamNotificationsTimer(epoch1)
	time.Sleep(15 * time.Millisecond)
	cancel1()
	svc.statsMu.Lock()
	svc.stats.StreamConnected = false
	svc.statsMu.Unlock()
	time.Sleep(50 * time.Millisecond)

	if got := repo.snapshot(); len(got) != 0 {
		t.Fatalf("short flap emitted %v, want 0 webhook events", got)
	}

	// 2. Stable stream (>= goLiveNotificationDelay): fires STREAM_STARTED once
	// and marks webhookStartedEpoch == epoch2.
	sess2 := newSourceInfoSession("stable-1")
	svc.statsMu.Lock()
	svc.stats.StreamConnected = true
	svc.broadcastEpoch++
	epoch2 := svc.broadcastEpoch
	svc.statsMu.Unlock()
	svc.sessionMu.Lock()
	svc.currentSession = sess2
	svc.sessionMu.Unlock()

	cancel2 := svc.startLiveStreamNotificationsTimer(epoch2)
	defer cancel2()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(repo.snapshot()) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := repo.snapshot(); len(got) != 1 || got[0] != models.StreamStarted {
		t.Fatalf("stable stream events = %v, want [STREAM_STARTED]", got)
	}

	svc.lifecycleMu.Lock()
	announcedEpoch := svc.webhookStartedEpoch
	svc.lifecycleMu.Unlock()
	if announcedEpoch != epoch2 {
		t.Fatalf("webhookStartedEpoch = %d, want %d", announcedEpoch, epoch2)
	}

	// 3. Reconnect within debounce window (< 200ms): does NOT fire a second
	// STREAM_STARTED even if it stays live past goLiveNotificationDelay.
	sess3 := newSourceInfoSession("debounce-1")
	svc.statsMu.Lock()
	svc.stats.StreamConnected = true
	svc.broadcastEpoch++
	epoch3 := svc.broadcastEpoch
	svc.statsMu.Unlock()
	svc.sessionMu.Lock()
	svc.currentSession = sess3
	svc.sessionMu.Unlock()

	cancel3 := svc.startLiveStreamNotificationsTimer(epoch3)
	defer cancel3()
	time.Sleep(80 * time.Millisecond)

	if got := repo.snapshot(); len(got) != 1 {
		t.Fatalf("reconnect within debounce emitted %v, want only 1 STREAM_STARTED", got)
	}
}
