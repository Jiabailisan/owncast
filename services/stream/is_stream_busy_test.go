package stream

import (
	"testing"
	"time"

	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/utils"
)

func TestIsStreamBusyTrueDuringWarmUpAndOfflineClearsViewers(t *testing.T) {
	now := utils.NullTime{Time: time.Now(), Valid: true}
	svc := &Service{
		stats: &models.Stats{
			StreamConnected: true,
			LastConnectTime: &now,
			Viewers: map[string]*models.Viewer{
				"v1": {ClientID: "v1"},
			},
		},
	}
	svc.onlineWaitNanos.Store(int64(15 * time.Second))

	// Public IsStreamConnected waits for the 15s HLS warm-up, but IsStreamBusy
	// must report true immediately so WebRTC restarts and concurrent publishers
	// cannot disrupt the active stream.
	if svc.IsStreamConnected() {
		t.Fatal("expected IsStreamConnected() to be false during warm-up")
	}
	if !svc.IsStreamBusy() {
		t.Fatal("expected IsStreamBusy() to be true during warm-up")
	}

	svc.beginOffline()
	if got := svc.GetActiveViewers(); len(got) != 0 {
		t.Fatalf("expected 0 active viewers immediately after beginOffline, got %d", len(got))
	}
	if svc.IsStreamBusy() {
		t.Fatal("expected IsStreamBusy() to be false when offline and idle")
	}
}
