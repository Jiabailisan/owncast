package handlers

import (
	"bytes"
	"crypto/md5" // nolint:gosec
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/owncast/owncast/config"
	"github.com/owncast/owncast/config/settings"
	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/services/cache"
	"github.com/owncast/owncast/static"
	"github.com/owncast/owncast/utils"
	"github.com/owncast/owncast/webserver/router/middleware"
)

// IndexHandler handles the default index route. When a custom viewer frontend
// directory is active it serves the viewer (and static assets) from that
// directory instead of the embedded bundle; /admin, /api, /hls, /ws, /webrtc,
// federation and /.well-known are registered separately and keep working.
func (h *Handlers) IndexHandler(w http.ResponseWriter, r *http.Request) {
	cleanedPath := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	isAdminPath := cleanedPath == "/admin" || strings.HasPrefix(cleanedPath, "/admin/")
	if !isAdminPath {
		middleware.EnableCors(w)
	}

	// /admin always keeps the built-in bundle so an operator can never lock
	// themselves out with a broken custom viewer directory.
	if !isAdminPath {
		if appearance := h.resolveAppearance(); appearance.Mode == settings.FrontendCustomFrontend {
			h.serveCustomFrontend(w, r, appearance.FrontendDir)
			return
		}
	}

	isIndexRequest := r.URL.Path == "/" || r.URL.Path == "/index.html"

	if isIndexRequest && (utils.IsUserAgentAPlayer(r.UserAgent()) || requestAcceptsVideo(r)) {
		http.Redirect(w, r, "/hls/stream.m3u8", http.StatusTemporaryRedirect)
		return
	}

	// For search engine bots and social scrapers return a special
	// server-rendered page.
	if utils.IsUserAgentABot(r.UserAgent()) && isIndexRequest {
		h.handleScraperMetadataPage(w, r)
		return
	}

	// Set a cache control header (authenticated admin HTML must not be marked public).
	if isAdminPath {
		w.Header().Set("Cache-Control", "private, no-store")
	} else {
		middleware.SetCachingHeaders(w, r)
	}

	nonceRandom, _ := utils.GenerateRandomString(16)

	// Set our global HTTP headers
	middleware.SetHeaders(w, fmt.Sprintf("nonce-%s", nonceRandom))

	if isIndexRequest {
		h.renderIndexHtml(w, r, nonceRandom)
		return
	}

	serveWeb(w, r)
}

func requestAcceptsVideo(r *http.Request) bool {
	for _, accept := range r.Header.Values("Accept") {
		for _, mediaRange := range strings.Split(accept, ",") {
			mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(mediaRange))
			if err != nil {
				continue
			}

			if quality, ok := params["q"]; ok {
				q, err := strconv.ParseFloat(quality, 64)
				if err != nil || q <= 0 || q > 1 {
					continue
				}
			}

			if strings.HasPrefix(mediaType, "video/") ||
				mediaType == "application/vnd.apple.mpegurl" ||
				mediaType == "application/x-mpegurl" {
				return true
			}
		}
	}

	return false
}

func (h *Handlers) renderIndexHtml(w http.ResponseWriter, r *http.Request, nonce string) {
	type serverSideContent struct {
		Name             string
		Summary          string
		RequestedURL     string
		TagsString       string
		ThumbnailURL     string
		Thumbnail        string
		Image            string
		StatusJSON       string
		ServerConfigJSON string
		EmbedVideo       string
		Nonce            string
	}

	status := h.getStatusResponse()
	sb, err := json.Marshal(status)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	config := h.getConfigResponse(r)
	cb, err := json.Marshal(config)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	configRepository := h.configRepository
	content := serverSideContent{
		Name:             configRepository.GetServerName(),
		Summary:          configRepository.GetServerSummary(),
		RequestedURL:     fmt.Sprintf("%s%s", configRepository.GetServerURL(), "/"),
		TagsString:       strings.Join(configRepository.GetServerMetadataTags(), ","),
		ThumbnailURL:     thumbnailFilename,
		Thumbnail:        thumbnailFilename,
		Image:            "logo/external",
		StatusJSON:       string(sb),
		ServerConfigJSON: string(cb),
		EmbedVideo:       "embed/video",
		Nonce:            nonce,
	}

	index, err := static.GetWebIndexTemplate()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Use a buffer to ensure that we do not write a partial response header before checking for errors
	var buf bytes.Buffer
	if err := index.Execute(&buf, content); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// MetadataPage represents a server-rendered web page for bots and web scrapers.
type MetadataPage struct {
	RequestedURL  string
	Image         string
	Thumbnail     string
	TagsString    string
	Summary       string
	Name          string
	Tags          []string
	SocialHandles []models.SocialHandle
}

// Return a basic HTML page with server-rendered metadata from the config
// to give to Opengraph clients and web scrapers (bots, web crawlers, etc).
func (h *Handlers) handleScraperMetadataPage(w http.ResponseWriter, r *http.Request) {
	configRepository := h.configRepository
	scheme := "http"
	host := r.Host
	hasConfiguredSiteURL := false
	if siteURL := strings.TrimSpace(configRepository.GetServerURL()); siteURL != "" {
		if parsed, err := url.Parse(siteURL); err == nil {
			if parsed.Scheme != "" {
				scheme = parsed.Scheme
			}
			// Prefer the configured canonical host over the untrusted request Host
			// header so spoofed bot requests cannot poison the shared metadata cache.
			if parsed.Host != "" {
				host = parsed.Host
				hasConfiguredSiteURL = true
			}
		}
	}

	// Only cache under a single fixed cache container when ServerURL is configured;
	// creating per-Host caches via GetOrCreate(dynamicKey) leaks caches and
	// goroutines indefinitely under spoofed Host headers.
	cacheKey := scheme + "://" + host
	var c *cache.Instance
	if hasConfiguredSiteURL {
		cacheHtmlExpiration := time.Duration(60) * time.Second
		c = h.cache.GetOrCreate("bot-scraper-html", cacheHtmlExpiration)
		cachedHtml := c.Get(cacheKey)
		if cachedHtml != nil {
			middleware.SetCachingHeaders(w, r)
			w.Header().Set("ETag", fmt.Sprintf("%x", md5.Sum(cachedHtml))) // nolint:gosec
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(cachedHtml)
			return
		}
	}

	tmpl, err := static.GetBotMetadataTemplate()
	if err != nil {
		log.Errorln(err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	baseURL := &url.URL{Scheme: scheme, Host: host}
	fullURL := baseURL.ResolveReference(&url.URL{Path: r.URL.Path})
	imageURL := baseURL.ResolveReference(&url.URL{Path: "/logo/external"})

	status := h.stream.GetStatus()

	// If the thumbnail does not exist or we're offline then just use the logo image
	var thumbnailURL string
	if status.Online && utils.DoesFileExists(filepath.Join(config.DataDirectory, "tmp", thumbnailFilename)) {
		thumbnailURL = baseURL.ResolveReference(&url.URL{Path: "/" + thumbnailFilename}).String()
	} else {
		thumbnailURL = imageURL.String()
	}

	tagsString := strings.Join(configRepository.GetServerMetadataTags(), ",")
	metadata := MetadataPage{
		Name:          configRepository.GetServerName(),
		RequestedURL:  fullURL.String(),
		Image:         imageURL.String(),
		Summary:       configRepository.GetServerSummary(),
		Thumbnail:     thumbnailURL,
		TagsString:    tagsString,
		Tags:          configRepository.GetServerMetadataTags(),
		SocialHandles: configRepository.GetSocialHandles(),
	}

	// Cache the rendered HTML
	var b bytes.Buffer
	if err := tmpl.Execute(&b, metadata); err != nil {
		log.Errorln(err)
	}
	if c != nil {
		c.Set(cacheKey, b.Bytes())
	}

	// Set a cache header
	middleware.SetCachingHeaders(w, r)
	w.Header().Set("ETag", fmt.Sprintf("%x", md5.Sum(b.Bytes()))) // nolint:gosec
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err = w.Write(b.Bytes()); err != nil {
		log.Errorln(err)
	}
}
