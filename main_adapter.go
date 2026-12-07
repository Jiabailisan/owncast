package main

import (
	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/services/stream"
	"github.com/owncast/owncast/services/webrtc"
)

// webRTCStreamAdapter adapts *webrtc.Service to the narrow stream.WebRTCProvider
// contract, keeping the Pion implementation out of the stream package.
type webRTCStreamAdapter struct {
	service *webrtc.Service
}

var _ stream.WebRTCProvider = webRTCStreamAdapter{}

// Enabled implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) Enabled() bool {
	return a.service.Enabled()
}

// SetVariants implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) SetVariants(variants []models.StreamOutputVariant) (uint64, error) {
	return a.service.SetVariants(variants)
}

// OpenMediaLeg implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) OpenMediaLeg(variantIndex int, generation uint64) (stream.WebRTCMediaLeg, error) {
	leg, err := a.service.OpenMediaLeg(variantIndex, generation)
	if err != nil {
		return nil, err
	}
	return leg, nil
}

// VariantGeneration implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) VariantGeneration() uint64 {
	return a.service.VariantGeneration()
}

// DisableVariants implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) DisableVariants(generation uint64, variantIndices []int) {
	a.service.DisableVariants(generation, variantIndices)
}

// CloseMediaLeg implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) CloseMediaLeg(variantIndex int) error {
	return a.service.CloseMediaLeg(variantIndex)
}

// ViewerCount implements stream.WebRTCProvider.
func (a webRTCStreamAdapter) ViewerCount() int {
	return a.service.ViewerCount()
}
