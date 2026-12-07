package handlers

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/owncast/owncast/config"
	"github.com/owncast/owncast/metrics"
	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/utils"
	"github.com/owncast/owncast/webserver/router/middleware"
)

// hlsVariantIndexFromPath returns the output variant directory of an HLS
// path, relative to /hls/. HLS playlists and segments for a variant live
// under "<index>/" (e.g. "0/stream.m3u8", "1/stream-abc-42.ts"); the master
// playlist "stream.m3u8" has no variant. A path that does not start with a
// non-negative integer is not a variant path.
func hlsVariantIndexFromPath(relativePath string) (int, bool) {
	first, _, found := strings.Cut(relativePath, "/")
	if !found || first == "" {
		return 0, false
	}

	index, err := strconv.Atoi(first)
	if err != nil || index < 0 {
		return 0, false
	}

	return index, true
}

// HandleHLSRequest will manage all requests to HLS content.
func (h *Handlers) HandleHLSRequest(w http.ResponseWriter, r *http.Request) {
	// Sanity check to limit requests to HLS file types.
	if filepath.Ext(r.URL.Path) != ".m3u8" && filepath.Ext(r.URL.Path) != ".ts" {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	requestedPath := r.URL.Path
	relativePath := strings.TrimPrefix(requestedPath, "/hls/")
	if !filepath.IsLocal(relativePath) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// If using external storage then only allow requests for the
	// master playlist at stream.m3u8, no variants or segments.
	if h.cachedS3Enabled() && relativePath != "stream.m3u8" {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Players that support CMCD attach their own playback measurements to
	// media requests; harvest them only after verifying the requested HLS file
	// exists and the stream is live so 404/offline probes cannot pollute metrics.
	requestClientID := utils.GenerateClientIDFromRequest(r)

	isPlaylist := path.Ext(r.URL.Path) == ".m3u8"
	if isPlaylist {
		// Playlists should never be cached.
		middleware.DisableCache(w)

		// Force the correct content type
		w.Header().Set("Content-Type", "application/x-mpegURL")
	} else {
		cacheTime := utils.GetCacheDurationSecondsForPath(relativePath)
		w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(cacheTime))
	}
	middleware.EnableCors(w)

	file, err := os.OpenInRoot(config.HLSStoragePath, relativePath)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || info.IsDir() {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Only record viewer/CMCD metrics after verifying the requested file exists
	// on disk and the stream is live so 404/offline probes cannot inflate viewer
	// counts or exhaust CMCD tracking maps.
	if h.stream.IsStreamConnected() {
		if cmcdKeys := parseCMCDRequest(r); cmcdKeys != nil {
			h.registerCMCDKeys(cmcdClientID(r, cmcdKeys), requestClientID, cmcdKeys)
		}
	}
	if isPlaylist {
		viewer := models.GenerateViewerFromRequest(r)
		if variantIndex, ok := hlsVariantIndexFromPath(relativePath); ok {
			h.stream.SetViewerActiveWithVariant(&viewer, variantIndex)
		} else {
			h.stream.SetViewerActive(&viewer)
		}
	}

	// Time online segment transfers as a server-side observation. Playlist
	// requests and offline streams cannot be observed, so avoid their metrics
	// lock acquisition on this hot path.
	observe := !isPlaylist && h.stream.IsStreamConnected()
	var observation metrics.ServerObservation
	if observe {
		observation = h.metrics.ServerObservationFor(requestClientID)
		observe = !observation.Suppressed
	}

	cw := &countingResponseWriter{ResponseWriter: w}
	start := time.Now()
	http.ServeContent(cw, r, relativePath, info.ModTime(), file)
	if observe {
		h.registerServedSegmentMetrics(r, observation.ClientID, requestClientID, cw.bytes, time.Since(start), observation.SpeedKnown)
	}
}
