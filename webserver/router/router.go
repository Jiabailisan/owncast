package router

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CAFxX/httpcompression"
	"github.com/go-chi/chi/v5"
	chiMW "github.com/go-chi/chi/v5/middleware"
	log "github.com/sirupsen/logrus"

	"github.com/owncast/owncast/config"
	apcontrollers "github.com/owncast/owncast/services/activitypub/controllers"
	"github.com/owncast/owncast/webserver/handlers"
	"github.com/owncast/owncast/webserver/router/middleware"
)

const pluginUploadReadTimeout = 5 * time.Minute

func rejectDotSegmentPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, segment := range strings.Split(r.URL.Path, "/") {
			if segment == ".." {
				http.Error(w, "invalid path", http.StatusBadRequest)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func withPluginUploadReadTimeout(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/admin/plugins" {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(pluginUploadReadTimeout))
		}

		next.ServeHTTP(w, r)
	})
}

// Start starts the router for the http, ws, and rtmp.
//
// cfg supplies the bound port + IP for the public web server. h carries
// dependency-injected handler methods. Free-function handlers (the
// majority during the migration) are referenced directly by package
// path; methods on *handlers.Handlers are registered via the h receiver.
// mw carries the methodified HTTP middleware (admin basic-auth, federation
// content-type gating). apc carries the methodified ActivityPub HTTP
// handler set.
func Start(cfg *config.Config, enableVerboseLogging bool, h *handlers.Handlers, mw *middleware.Middleware, apc *apcontrollers.Controllers, pluginContent http.Handler, pluginAdmin http.Handler, viewerAuthGate func(http.Handler) http.Handler, webrtcHandler http.Handler) error {
	return StartWithContext(context.Background(), cfg, enableVerboseLogging, h, mw, apc, pluginContent, pluginAdmin, viewerAuthGate, webrtcHandler)
}

// StartWithContext starts the HTTP server and performs graceful shutdown when ctx is cancelled.
func StartWithContext(ctx context.Context, cfg *config.Config, enableVerboseLogging bool, h *handlers.Handlers, mw *middleware.Middleware, apc *apcontrollers.Controllers, pluginContent http.Handler, pluginAdmin http.Handler, viewerAuthGate func(http.Handler) http.Handler, webrtcHandler http.Handler) error {
	// @behlers New Router
	r := chi.NewRouter()

	// Middlewares
	if enableVerboseLogging {
		r.Use(chiMW.RequestLogger(&chiMW.DefaultLogFormatter{Logger: log.StandardLogger(), NoColor: true}))
	}
	r.Use(chiMW.Recoverer)
	// Reject percent-encoded or raw ".." segments before route matching and
	// auth middleware so prefix-matched routes (/admin/*, /plugins/*) cannot be
	// bypassed by traversal paths that http.FileServer or plugins later clean.
	r.Use(rejectDotSegmentPaths)

	// Viewer-authentication gate (from a plugin holding auth.gate). Mounted
	// ahead of every route so an unauthenticated visitor can't reach the page,
	// the video, chat, or the API. No-op while no such plugin is enabled; it
	// internally exempts the gate plugin's own routes, /admin, and
	// self-credentialed requests.
	if viewerAuthGate != nil {
		r.Use(viewerAuthGate)
	}

	// WebRTC low-latency delivery (WHEP signaling). nil when the WebRTC
	// service is disabled, in which case the endpoint must not exist at all.
	if webrtcHandler != nil {
		r.Handle("/webrtc", webrtcHandler)
		r.Handle("/webrtc/*", webrtcHandler)
	}

	addStaticFileEndpoints(r, h, apc)

	// websocket
	r.HandleFunc("/ws", h.HandleWebsocketConnection)

	// serve files under /public/ without directory listings and with hardened
	// headers so uploaded assets can never execute scripts on this origin.
	publicFS := http.FileServer(http.Dir(config.PublicFilesPath))
	r.Handle("/public/*", http.StripPrefix("/public/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "" || strings.HasSuffix(req.URL.Path, "/") {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		publicFS.ServeHTTP(w, req)
	})))

	// Return HLS video
	r.HandleFunc("/hls/*", h.HandleHLSRequest)

	// The admin web app.
	r.HandleFunc("/admin/*", mw.RequireAdminAuth(h.IndexHandler))

	// Single ActivityPub Actor
	r.HandleFunc("/federation/user/*", mw.RequireActivityPubOrRedirect(apc.ActorHandler))

	// Single AP object
	r.HandleFunc("/federation/*", mw.RequireActivityPubOrRedirect(apc.ObjectHandler))

	// Plugin-served content: /plugins/<name>/* (static assets, dynamic
	// on_http_request handlers, and host-owned SSE streams). nil when the
	// plugin host is disabled or failed to start.
	if pluginContent != nil {
		r.Handle("/plugins/*", pluginContent)
	}

	// The primary web app.
	r.HandleFunc("/*", h.IndexHandler)

	// mount the api
	r.Mount("/api/", handlers.New(h).Handler())

	// Create a custom mux handler to intercept the /debug/vars endpoint.
	// This is a hack because Prometheus enables this endpoint by default
	// due to its use of expvar and we do not want this exposed.
	rootHandler := r
	m := http.NewServeMux()

	// Plugin management API. Mounted on the outer mux (beside the OpenAPI
	// /api router, which owns /api/* via chi) so these routes don't collide
	// with the generated handler. nil when the plugin host is disabled.
	// Wrap with Recoverer and protect viewer-facing plugin endpoints with
	// viewerAuthGate so they do not bypass gate authentication.
	if pluginAdmin != nil {
		recoveredPluginAdmin := chiMW.Recoverer(pluginAdmin)
		gatedPluginPublic := recoveredPluginAdmin
		if viewerAuthGate != nil {
			gatedPluginPublic = chiMW.Recoverer(viewerAuthGate(pluginAdmin))
		}
		m.Handle("/api/admin/plugins", recoveredPluginAdmin)
		m.Handle("/api/admin/plugins/", recoveredPluginAdmin)
		// Plugin registry browse + install. Sibling prefix of
		// /api/admin/plugins/ so the trailing-slash matcher above
		// doesn't claim these paths. The pluginAdmin mux dispatches
		// the action (list / install) internally.
		m.Handle("/api/admin/plugin-registry/", recoveredPluginAdmin)
		m.Handle("/api/plugins/actions", gatedPluginPublic)
		// Plugin icons: GET /api/plugins/<name>/icon. The pluginAdmin
		// mux narrows on the /icon suffix internally; this prefix
		// mount just routes the namespace.
		m.Handle("/api/plugins/", gatedPluginPublic)
	}

	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/debug/vars":
			w.WriteHeader(http.StatusNotFound)
			return
		case "/embed/chat/", "/embed/chat":
			// Redirect /embed/chat
			http.Redirect(w, r, "/embed/chat/readonly", http.StatusTemporaryRedirect)
		default:
			rootHandler.ServeHTTP(w, r)
		}
	})

	port := cfg.WebServerPort
	ip := cfg.WebServerIP

	// Allow cleartext (unencrypted) HTTP/2 in addition to HTTP/1, replacing the
	// previously used and now-deprecated golang.org/x/net/http2/h2c wrapper.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	compress, _ := newHTTPCompressionAdapter()
	compressedHandler := compress(m)
	selectiveCompress := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Bypass compression for already-compressed media segments, static public
		// files, and explicit Range requests so httpcompression neither burns CPU
		// on MPEG-TS video nor strips Range/Accept-Ranges headers.
		if r.Header.Get("Range") != "" ||
			strings.HasSuffix(r.URL.Path, ".ts") ||
			strings.HasPrefix(r.URL.Path, "/public/") {
			m.ServeHTTP(w, r)
			return
		}
		compressedHandler.ServeHTTP(w, r)
	})
	server := &http.Server{
		Addr:              net.JoinHostPort(ip, strconv.Itoa(port)),
		ReadHeaderTimeout: 4 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		Handler:           withPluginUploadReadTimeout(selectiveCompress),
		Protocols:         protocols,
	}

	if ip != "0.0.0.0" {
		log.Infof("Web server is listening at %s:%d.", ip, port)
	} else {
		log.Infof("Web server is listening on port %d.", port)
	}
	log.Infoln("Configure this server by visiting /admin.")

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		log.Infoln("Shutdown signal received; stopping HTTP server gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Warnln("HTTP server graceful shutdown error:", err)
		}
		err := <-errCh
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func newHTTPCompressionAdapter() (func(http.Handler) http.Handler, error) {
	// Whitelist text-based and playlist/API responses only so already-compressed
	// binary assets (MPEG-TS video segments, JPEG/PNG/GIF/WebP images, WOFF2
	// fonts) are never re-compressed on the CPU.
	return httpcompression.DefaultAdapter(
		httpcompression.ContentTypes([]string{
			"text/html",
			"text/css",
			"text/plain",
			"text/javascript",
			"application/javascript",
			"application/json",
			"application/activity+json",
			"application/ld+json",
			"application/jrd+json",
			"application/manifest+json",
			"application/vnd.apple.mpegurl",
			"application/x-mpegurl",
			"application/xml",
			"text/xml",
			"image/svg+xml",
		}, false),
	)
}

func addStaticFileEndpoints(r chi.Router, h *handlers.Handlers, apc *apcontrollers.Controllers) {
	// Images
	r.HandleFunc("/thumbnail.jpg", h.GetThumbnail)
	r.HandleFunc("/preview.gif", h.GetPreview)
	r.HandleFunc("/logo", h.GetLogo)
	r.HandleFunc("/favicon.ico", h.GetFavicon)
	// return a logo that's compatible with external social networks
	r.HandleFunc("/logo/external", h.GetCompatibleLogo)

	// Custom Javascript
	r.HandleFunc("/customjavascript", h.ServeCustomJavascript)

	// Custom player module (spec 7.3). 404 unless custom-player mode is active.
	r.HandleFunc("/custom-player/player.js", h.ServeCustomPlayer)

	// robots.txt
	r.HandleFunc("/robots.txt", h.GetRobotsDotTxt)

	// Return a single emoji image.
	emojiDir := config.EmojiDir
	if !strings.HasSuffix(emojiDir, "*") {
		emojiDir += "*"
	}
	r.HandleFunc(emojiDir, handlers.GetCustomEmojiImage)

	// WebFinger
	r.HandleFunc("/.well-known/webfinger", apc.WebfingerHandler)

	// Host Metadata
	r.HandleFunc("/.well-known/host-meta", apc.HostMetaController)

	// Nodeinfo v1
	r.HandleFunc("/.well-known/nodeinfo", apc.NodeInfoController)

	// x-nodeinfo v2
	r.HandleFunc("/.well-known/x-nodeinfo2", apc.XNodeInfo2Controller)

	// Nodeinfo v2
	r.HandleFunc("/nodeinfo/2.0", apc.NodeInfoV2Controller)

	// Instance details
	r.HandleFunc("/api/v1/instance", apc.InstanceV1Controller)
}
