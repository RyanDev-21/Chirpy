package ws

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"RyanDev-21.com/Chirpy/internal/platform/reqctx"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// this is standard way of doing this i guess
const (
	writeWait = 10 * time.Second

	pongWait = 60 * time.Second

	pingPeriod = (pongWait * 9) / 10

	// room for a WebRTC session description in call signalling
	maxMessageSize = 24 << 10
)

type Client struct {
	Hub    *Hub
	Conn   *websocket.Conn
	Send   chan []byte
	UserID uuid.UUID
	// ID tells this connection (device) apart from the user's others.
	ID uuid.UUID
	// Device is the app install (X-Chirpy-Device), zero if not sent; Web
	// for the web app.
	Device uuid.UUID
	Web    bool

	// mediaSince/mediaCount throttle Media* events (ReadPump only).
	mediaSince time.Time
	mediaCount int

	// lastTyping throttles typing events per target chat. Only ReadPump's
	// goroutine touches it, so it needs no lock.
	lastTyping map[uuid.UUID]time.Time
}

// mediaPerMinute caps the Media* events one connection may send.
const mediaPerMinute = 30

func (c *Client) allowMedia(now time.Time) bool {
	if now.Sub(c.mediaSince) >= time.Minute {
		c.mediaSince, c.mediaCount = now, 0
	}
	c.mediaCount++
	return c.mediaCount <= mediaPerMinute
}

// typingInterval is the minimum gap between two typing events a connection
// may send to the same chat. Extra events are dropped before the policy
// lookup, so key-mashing cannot drain Redis command quotas.
const typingInterval = 3 * time.Second

// allowTyping reports whether a typing event for chat `to` may go out now.
func (c *Client) allowTyping(to uuid.UUID, now time.Time) bool {
	if c.lastTyping == nil {
		c.lastTyping = make(map[uuid.UUID]time.Time)
	}
	if last, ok := c.lastTyping[to]; ok && now.Sub(last) < typingInterval {
		return false
	}
	if len(c.lastTyping) > 256 { // a client cannot grow this without bound
		clear(c.lastTyping)
	}
	c.lastTyping[to] = now
	return true
}

func NewClient(hub *Hub, conn *websocket.Conn, send chan []byte, userID uuid.UUID) *Client {
	return &Client{
		Hub:    hub,
		Conn:   conn,
		Send:   send,
		UserID: userID,
		ID:     uuid.New(),
	}
}

var newline = []byte{'\n'}

// read message from the connection
// and Send the msg to the Broadcast channel
func (c *Client) ReadPump() {
	defer func() {
		c.Hub.Unregister <- c
		c.Conn.Close()
	}()

	c.Conn.SetReadLimit(maxMessageSize)
	c.Conn.SetReadDeadline(time.Now().Add(pongWait))
	// when it recieve pong message from the connection will add more sec to deadline
	c.Conn.SetPongHandler(func(string) error { c.Conn.SetReadDeadline(time.Now().Add(pongWait)); return nil })

	var rawMsg json.RawMessage
	for {
		// maybe consider only accepting the msg.Content
		// NOTE::this read json as we are writing json maybe consider writing raw bytes
		err := c.Conn.ReadJSON(&rawMsg)
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				c.Hub.logger.Debug("websocket closed unexpectedly", "user_id", c.UserID, "error", err)
			}
			break
		}

		var eventMap InCommingEvent
		if err := json.Unmarshal(rawMsg, &eventMap); err != nil {
			continue
		}

		c.handleEvent(eventMap)
	}
}

// read from the Send chanel and write it to the connection
func (c *Client) WritePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.Conn.Close()
	}()
	for {
		select {
		case message, ok := <-c.Send:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				// The Hub closed the channel
				c.Conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			w, err := c.Conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			w.Write(message)
			n := len(c.Send)
			for i := 0; i < n; i++ {
				w.Write(newline)
				w.Write(<-c.Send)
			}

			if err := w.Close(); err != nil {
				return
			}
		case <-ticker.C:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// handleEvent routes a client-sent event through the hub's policy. Rejected
// or malformed events are dropped without telling the sender.
func (c *Client) handleEvent(ev InCommingEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if strings.HasPrefix(ev.Event, "Media") {
		if h := c.Hub.media; h != nil && c.Device != uuid.Nil && c.allowMedia(time.Now()) {
			mctx, mcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer mcancel()
			h.HandleMedia(mctx, c.UserID, reqctx.Device{ID: c.Device, Web: c.Web}, ev.Event, ev.Payload)
		}
		return
	}
	if strings.HasPrefix(ev.Event, "Call") {
		if h := c.Hub.calls; h != nil {
			h.HandleCall(ctx, Conn{User: c.UserID, ID: c.ID}, ev.Event, ev.Payload)
		}
		return
	}
	switch ev.Event {
	case EventTyping:
		var p InCommingEventForTyping
		to, err := decodeTarget(ev.Payload, &p, func() string { return p.ToID })
		if err != nil {
			c.Hub.logger.Debug("ignoring malformed websocket event", "user_id", c.UserID, "event", ev.Event)
			return
		}
		if !c.allowTyping(to, time.Now()) {
			return
		}
		group := p.Type == "public"
		targets, err := c.Hub.policy.TypingTargets(ctx, c.UserID, to, group)
		if err != nil {
			c.Hub.logger.Warn("typing policy failed", "user_id", c.UserID, "error", err)
			return
		}
		out := OutGoingEventForTyping{FromID: c.UserID.String()}
		if group {
			out.GroupID = to.String()
		}
		_ = c.Hub.WriteToUsers(targets, Event{Event: EventTyping, Payload: out})
	case EventSeen:
		var p InCommingEventForSeen
		to, err := decodeTarget(ev.Payload, &p, func() string { return p.ToID })
		if err != nil {
			c.Hub.logger.Debug("ignoring malformed websocket event", "user_id", c.UserID, "event", ev.Event)
			return
		}
		ok, err := c.Hub.policy.SeenAllowed(ctx, c.UserID, to)
		if err != nil {
			c.Hub.logger.Warn("seen policy failed", "user_id", c.UserID, "error", err)
			return
		}
		if ok {
			_ = c.Hub.WriteIntoConnection(to, Event{Event: EventSeen, Payload: OutGoingEventForSeen{MsgID: p.MsgID, FromID: c.UserID.String()}})
		}
	}
}

func decodeTarget[T any](raw json.RawMessage, v *T, id func() string) (uuid.UUID, error) {
	if err := json.Unmarshal(raw, v); err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(id())
}
