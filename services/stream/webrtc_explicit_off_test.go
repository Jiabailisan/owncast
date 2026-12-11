package stream

import (
	"testing"

	"github.com/owncast/owncast/models"
)

func TestEffectiveWebRTCVariantsRespectsExplicitOffWithoutAnyEnabledVariant(t *testing.T) {
	variants := []models.StreamOutputVariant{
		{VideoBitrate: 3000},
		{VideoBitrate: 1200, Outputs: &models.VariantOutputs{WebRTC: &models.ProtocolOutputSettings{Enabled: models.BoolPtr(false)}}},
	}

	effective := effectiveWebRTCVariants(variants)
	if !effective[0].WebRTCEnabled() {
		t.Fatal("an unmapped HLS variant must follow HLS while no variant is explicitly enabled")
	}
	if effective[1].WebRTCEnabled() {
		t.Fatal("a variant switched off for WebRTC must stay off")
	}
	if variants[1].WebRTCEnabled() || variants[0].Outputs != nil {
		t.Fatal("effectiveWebRTCVariants must not mutate its input")
	}
}
