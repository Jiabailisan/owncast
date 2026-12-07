package chat

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"

	"github.com/gorilla/websocket"

	"github.com/owncast/owncast/config"
	"github.com/owncast/owncast/models"
	"github.com/owncast/owncast/services/chat/events"
	"github.com/owncast/owncast/services/geoip"
)

// Client represents a single chat client.
type Client struct {
	ConnectedAt   time.Time `json:"connectedAt"`
	timeoutTimer  *time.Timer
	rateLimiter   *rate.Limiter
	messageFilter *ChatMessageFilter
	conn          *websocket.Conn
	User          *models.User `json:"user"`
	server        *Service
	Geo           *geoip.GeoDetails `json:"geo"`
	// Buffered channel of outbound messages.
	send         chan []byte
	accessToken  string
	IPAddress    string `json:"-"`
	UserAgent    string `json:"userAgent"`
	MessageCount int    `json:"messageCount"`
	Id           uint   `json:"-"`
	mu           sync.RWMutex
}

type chatClientEvent struct {
	client *Client
	data   []byte
}

const (
	// Time allowed to write a message to the peer.
	writeWait = 10 * time.Second

	// Time allowed to read the next pong message from the peer.
	pongWait = 60 * time.Second

	// Send pings to peer with this period. Must be less than pongWait.
	pingPeriod = (pongWait * 9) / 10

	// Maximum message size allowed from peer.
	// Larger messages get thrown away.
	// Messages > *2 the socket gets closed.
	maxMessageSize = config.MaxSocketPayloadSize

	// defaultChatRejectionTimeout is the fallback cooling-off duration applied
	// to a client that exceeds the chat rate limit thresholds. 10 seconds is
	// chosen as a balanced live-chat convention (similar to IRC/Twitch slow mode)
	// to suppress automated flood scripts without imposing an overly punitive
	// lockout on legitimate human users who sent multiple messages quickly.
	// This duration can be configured at service construction via chat.Deps.RejectionTimeout.
	defaultChatRejectionTimeout = 10 * time.Second
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,

	// Override default origin check to allow all clients, even those that
	// do not match our server.
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

var (
	newline = []byte{'\n'}
	space   = []byte{' '}
)

func (c *Client) sendConnectedClientInfo() {
	payload := events.ConnectedClientInfo{
		Event: events.Event{
			Type: events.ConnectedUserInfo,
		},
		User: c.GetUser(),
	}

	payload.SetDefaults()
	c.sendPayload(payload)
}

func (c *Client) readPump() {
	// Allow 3 messages every two seconds.
	limit := rate.Every(2 * time.Second / 3)
	c.rateLimiter = rate.NewLimiter(limit, 1)
	c.messageFilter = NewMessageFilter()

	defer func() {
		c.close()
	}()

	// If somebody is sending 2x the max message size they're likely a bad actor
	// and should be disconnected. Below we throw away messages > max size.
	c.conn.SetReadLimit(maxMessageSize * 2)

	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error { _ = c.conn.SetReadDeadline(time.Now().Add(pongWait)); return nil })
	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				c.close()
			}
			break
		}

		// Throw away messages greater than max message size.
		if len(message) > maxMessageSize {
			c.sendAction("Sorry, that message exceeded the maximum size and can't be delivered.")
			continue
		}

		// Check if this client is temporarily blocked from sending messages.
		if c.isInTimeout() {
			continue
		}

		// Guard against floods.
		if !c.passesRateLimit() {
			displayName := ""
			if u := c.GetUser(); u != nil {
				displayName = u.DisplayName
			}
			log.Warnln("Client", c.Id, displayName, "has exceeded the messaging rate limiting thresholds and messages are being rejected temporarily.")
			c.startChatRejectionTimeout()

			continue
		}

		// Check if this message passes the optional language filter

		if c.server.configRepository.GetChatSlurFilterEnabled() && !c.messageFilter.Allow(string(message)) {
			c.sendAction("Sorry, that message contained language that is not allowed in this chat.")
			continue
		}

		message = bytes.TrimSpace(bytes.ReplaceAll(message, newline, space))
		c.handleEvent(message)
	}
}

func (c *Client) GetUser() *models.User {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.User
}

func (c *Client) SetUser(u *models.User) {
	c.mu.Lock()
	c.User = u
	c.mu.Unlock()
}

func (c *Client) GetGeo() *geoip.GeoDetails {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Geo
}

func (c *Client) SetGeo(g *geoip.GeoDetails) {
	c.mu.Lock()
	c.Geo = g
	c.mu.Unlock()
}

func (c *Client) GetMessageCount() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.MessageCount
}

func (c *Client) IncrementMessageCount() {
	c.mu.Lock()
	c.MessageCount++
	c.mu.Unlock()
}

func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	c.mu.RLock()
	sendCh := c.send
	c.mu.RUnlock()
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()
	if sendCh == nil {
		return
	}

	for {
		select {
		case message, ok := <-sendCh:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				// The server closed the channel.
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			w, err := c.conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			if _, err := w.Write(message); err != nil {
				log.Debugln(err)
			}

			// Optimization: Send multiple events in a single websocket message.
			// Drain already-queued payloads using the local channel reference so
			// concurrent c.close() setting c.send = nil never races with reads.
		drain:
			for i := 0; i < 64; i++ {
				select {
				case nextMsg, more := <-sendCh:
					if !more {
						break drain
					}
					_, _ = w.Write(newline)
					_, _ = w.Write(nextMsg)
				default:
					break drain
				}
			}

			if err := w.Close(); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *Client) handleEvent(data []byte) {
	c.server.inbound <- chatClientEvent{data: data, client: c}
}

func (c *Client) close() {
	var displayName string
	if u := c.GetUser(); u != nil {
		displayName = u.DisplayName
	}
	log.Traceln("client closed:", displayName, c.Id, c.IPAddress)

	c.mu.Lock()
	if c.timeoutTimer != nil {
		c.timeoutTimer.Stop()
		c.timeoutTimer = nil
	}
	if c.send == nil {
		c.mu.Unlock()
		return
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
	close(c.send)
	c.send = nil
	c.mu.Unlock()

	// Do not hold c.mu while waiting for the server loop. The loop can be
	// delivering to this client and needs the same mutex before it can receive
	// the unregister request.
	if c.server != nil && c.server.unregister != nil {
		c.server.unregister <- c.Id
	}
}

func (c *Client) isInTimeout() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.timeoutTimer != nil
}

func (c *Client) passesRateLimit() bool {
	// If spam rate limiting is disabled, or the user is a moderator, always
	// allow the message.
	u := c.GetUser()
	if !c.server.configRepository.GetChatSpamProtectionEnabled() || (u != nil && u.IsModerator()) {
		return true
	}

	return (c.rateLimiter.Allow() && !c.isInTimeout())
}

func (c *Client) startChatRejectionTimeout() {
	c.mu.Lock()
	if c.send == nil || c.timeoutTimer != nil {
		c.mu.Unlock()
		return
	}

	timeout := defaultChatRejectionTimeout
	if c.server != nil && c.server.rejectionTimeout > 0 {
		timeout = c.server.rejectionTimeout
	}

	c.timeoutTimer = time.AfterFunc(timeout, func() {
		c.mu.Lock()
		c.timeoutTimer = nil
		c.mu.Unlock()
	})
	c.mu.Unlock()

	c.sendAction("You are temporarily blocked from sending chat messages due to perceived flooding.")
}

func (c *Client) sendPayload(payload interface{}) {
	var data []byte
	data, err := json.Marshal(payload)
	if err != nil {
		log.Errorln(err)
		return
	}

	// Never block the single chat event loop on one slow reader. trySend drops the
	// payload when this client's buffer is full instead of stalling every other
	// viewer's chat; the client resynchronises when it reconnects.
	if !c.trySend(data) {
		log.Debugln("chat: dropped a payload for a client whose buffer is full", c.Id)
	}
}

func (c *Client) trySend(data []byte) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.send == nil {
		return false
	}

	select {
	case c.send <- data:
		return true
	default:
		return false
	}
}

func (c *Client) sendAction(message string) {
	clientMessage := events.ActionEvent{
		MessageEvent: events.MessageEvent{
			Body: message,
		},
	}
	clientMessage.SetDefaults()
	clientMessage.RenderAndSanitizeMessageBody()
	c.sendPayload(clientMessage.GetBroadcastPayload())
}
