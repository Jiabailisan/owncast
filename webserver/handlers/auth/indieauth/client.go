package indieauth

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	log "github.com/sirupsen/logrus"

	ia "github.com/owncast/owncast/auth/indieauth"
	"github.com/owncast/owncast/config"
	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/persistence/userrepository"
	"github.com/owncast/owncast/services/chat"
	"github.com/owncast/owncast/utils"
	"github.com/owncast/owncast/webserver/router/middleware"
	webutils "github.com/owncast/owncast/webserver/utils"
)

// Handler bundles the dependencies the IndieAuth handlers need.
type Handler struct {
	chat           *chat.Service
	userRepository userrepository.UserRepository
	indieAuth      *ia.Service
	middleware     *middleware.Middleware
}

// Deps lists the dependencies of the IndieAuth Handler.
type Deps struct {
	Chat           *chat.Service
	UserRepository userrepository.UserRepository
	IndieAuth      *ia.Service
	Middleware     *middleware.Middleware
}

// New constructs the Handler.
func New(deps Deps) *Handler {
	return &Handler{
		chat:           deps.Chat,
		userRepository: deps.UserRepository,
		indieAuth:      deps.IndieAuth,
		middleware:     deps.Middleware,
	}
}

// StartAuthFlow will begin the IndieAuth flow for the current user.
func (h *Handler) StartAuthFlow(u models.User, w http.ResponseWriter, r *http.Request) {
	type request struct {
		AuthHost string `json:"authHost"`
	}

	type response struct {
		Redirect string `json:"redirect"`
	}

	var authRequest request
	p, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		webutils.WriteSimpleResponse(w, false, err.Error())
		return
	}

	if err := json.Unmarshal(p, &authRequest); err != nil {
		webutils.WriteSimpleResponse(w, false, err.Error())
		return
	}

	accessToken := r.URL.Query().Get("accessToken")

	redirectURL, err := h.indieAuth.StartAuthFlow(authRequest.AuthHost, u.ID, accessToken, u.DisplayName, requestOrigin(r))
	if err != nil {
		webutils.WriteSimpleResponse(w, false, err.Error())
		return
	}

	redirectResponse := response{
		Redirect: redirectURL.String(),
	}
	webutils.WriteResponse(w, redirectResponse)
}

// requestOrigin returns the public origin the viewer is using, so the IndieAuth
// client_id matches the hostname in the address bar. An empty result means the
// caller should fall back to the configured server URL.
func requestOrigin(r *http.Request) string {
	host := r.Host
	if host == "" {
		return ""
	}

	// A bare IP or localhost is not a domain an IndieAuth client can be
	// registered for, so let the configured server URL handle it.
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	if hostname == "localhost" || net.ParseIP(hostname) != nil {
		return ""
	}

	// Only derive origin from proxy headers or Host when arriving via a trusted
	// proxy or direct TLS; otherwise return "" so IndieAuth falls back to the
	// admin-configured ServerURL and untrusted Host/X-Forwarded-Proto headers
	// cannot poison callback URIs.
	trustedProxy := utils.IsTrustedProxyPeer(r.RemoteAddr)
	if !trustedProxy && r.TLS == nil {
		return ""
	}

	scheme := "https"
	if trustedProxy {
		if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "http" || proto == "https" {
			scheme = proto
		}
	}

	return scheme + "://" + host
}

// HandleRedirect will handle the redirect from an IndieAuth server to
// continue the auth flow.
func (h *Handler) HandleRedirect(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	request, response, err := h.indieAuth.HandleCallbackCode(code, state)
	if err != nil {
		log.Debugln(err)
		// Log every failure branch: the page is generic, and without this the
		// reason only existed in a debug-level line that production never emits.
		log.Warnln("IndieAuth callback failed:", err, "state:", r.URL.Query().Get("state"))

		msg := `Unable to complete authentication. <a href="/">Go back.</a><hr/>`
		_ = webutils.WriteString(w, msg, http.StatusBadRequest)
		return
	}

	// Check if a user with this auth already exists, if so, log them in.
	if u := h.userRepository.GetUserByAuth(response.Me, models.IndieAuth); u != nil {
		// Handle existing auth.
		log.Debugln("user with provided indieauth already exists, logging them in")

		// Update the current user's access token to point to the existing user id.
		accessToken := request.CurrentAccessToken
		userID := u.ID
		if err := h.userRepository.SetAccessTokenToOwner(accessToken, userID); err != nil {
			webutils.WriteSimpleResponse(w, false, err.Error())
			return
		}

		displayName := utils.MakeSafeStringOfLength(request.DisplayName, config.MaxChatDisplayNameLength)
		authenticatedDisplayName := utils.MakeSafeStringOfLength(u.DisplayName, config.MaxChatDisplayNameLength)
		if displayName != authenticatedDisplayName {
			loginMessage := fmt.Sprintf("**%s** is now authenticated as **%s**", displayName, authenticatedDisplayName)
			if err := h.chat.SendSystemAction(loginMessage, true); err != nil {
				log.Errorln(err)
			}
		}

		http.Redirect(w, r, "/", http.StatusTemporaryRedirect)

		return
	}

	// Otherwise, save this as new auth. The IndieAuth "me" URL is both the auth
	// key and the public profile link, so record it as the profile URL too.
	log.Debug("indieauth token does not already exist, saving it as a new one for the current user")
	if err := h.userRepository.AddAuth(request.UserID, response.Me, models.IndieAuth, &models.LinkedIdentityFields{ProfileURL: response.Me}); err != nil {
		webutils.WriteSimpleResponse(w, false, err.Error())
		return
	}

	// Update the current user's authenticated flag so we can show it in
	// the chat UI.
	if err := h.userRepository.SetUserAsAuthenticated(request.UserID); err != nil {
		log.Errorln(err)
	}

	http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
}
