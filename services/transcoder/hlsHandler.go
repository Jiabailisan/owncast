package transcoder

import (
	"sync"

	"github.com/owncast/owncast/models"
)

// HLSHandler gets told about available HLS playlists and segments.
type HLSHandler struct {
	mu               sync.RWMutex
	Storage          models.StorageProvider
	OnSegmentWritten func(localFilePath string)
}

// SetStorage swaps the backing StorageProvider safely while concurrent HTTP
// file-writer goroutines may still be serving trailing uploads.
func (h *HLSHandler) SetStorage(storage models.StorageProvider) {
	h.mu.Lock()
	h.Storage = storage
	h.mu.Unlock()
}

func (h *HLSHandler) getStorage() models.StorageProvider {
	h.mu.RLock()
	storage := h.Storage
	h.mu.RUnlock()
	return storage
}

// SegmentWritten is fired when a HLS segment is written to disk.
func (h *HLSHandler) SegmentWritten(localFilePath string) {
	if h.OnSegmentWritten != nil {
		h.OnSegmentWritten(localFilePath)
	}
	if storage := h.getStorage(); storage != nil {
		storage.SegmentWritten(localFilePath)
	}
}

// VariantPlaylistWritten is fired when a HLS variant playlist is written to disk.
func (h *HLSHandler) VariantPlaylistWritten(localFilePath string) {
	if storage := h.getStorage(); storage != nil {
		storage.VariantPlaylistWritten(localFilePath)
	}
}

// MasterPlaylistWritten is fired when a HLS master playlist is written to disk.
func (h *HLSHandler) MasterPlaylistWritten(localFilePath string) {
	if storage := h.getStorage(); storage != nil {
		storage.MasterPlaylistWritten(localFilePath)
	}
}
