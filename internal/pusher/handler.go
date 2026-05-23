package pusher

import (
	"encoding/json"
	"errors"
	"strings"
)

// Handler dispatches a single decoded WebSocket message from a client.
type Handler struct {
	Channels *ChannelManager
}

func NewHandler(channels *ChannelManager) *Handler {
	return &Handler{Channels: channels}
}

// Acknowledge emits the connection_established message clients expect right
// after the WebSocket upgrade.
func (h *Handler) Acknowledge(c Connection) {
	c.Send(formatPayload("connection_established", map[string]any{
		"socket_id":        c.ID(),
		"activity_timeout": c.App().ActivityTimeout,
	}, ""))
}

// Handle processes one decoded incoming message.
func (h *Handler) Handle(c Connection, raw []byte) {
	var msg IncomingMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		c.Send(errorPayload(4001, "Malformed message"))
		return
	}

	if strings.HasPrefix(msg.Event, "pusher:") {
		h.handlePusherEvent(c, msg)
		return
	}
	if strings.HasPrefix(msg.Event, "client-") {
		h.handleClientEvent(c, msg)
		return
	}
	// Unknown event; Reverb is permissive and ignores these.
}

func (h *Handler) handlePusherEvent(c Connection, msg IncomingMessage) {
	event := strings.TrimPrefix(msg.Event, "pusher:")
	switch event {
	case "ping":
		c.Send(formatPayload("pong", nil, ""))
	case "pong":
		c.Touch()
	case "subscribe":
		payload, err := decodeSubscribe(msg.Data)
		if err != nil {
			c.Send(errorPayload(4001, "Malformed subscribe payload"))
			return
		}
		h.subscribe(c, payload)
	case "unsubscribe":
		payload, err := decodeSubscribe(msg.Data)
		if err != nil || payload.Channel == "" {
			return
		}
		h.unsubscribe(c, payload.Channel)
	default:
		c.Send(errorPayload(4001, "Unknown pusher event: "+event))
	}
}

func (h *Handler) subscribe(c Connection, p SubscribePayload) {
	ch := h.Channels.FindOrCreate(c.App().ID, p.Channel)
	success, cached, broadcast, err := ch.Subscribe(c, p.Auth, p.ChannelData)
	if err != nil {
		var ae *authError
		if errors.As(err, &ae) {
			c.Send(errorPayload(ae.Code(), ae.Message()))
		} else {
			c.Send(errorPayload(4009, err.Error()))
		}
		return
	}
	c.Send(success)
	if cached != "" {
		c.Send(cached)
	}
	if broadcast != "" {
		// Broadcast member_added to *others* on the channel.
		ch.Broadcast(broadcast, c.ID())
	}
}

func (h *Handler) unsubscribe(c Connection, channelName string) {
	ch := h.Channels.Find(c.App().ID, channelName)
	if ch == nil {
		return
	}
	msg, empty := ch.Unsubscribe(c)
	if msg != "" {
		ch.Broadcast(msg, c.ID())
	}
	if empty {
		h.Channels.Remove(c.App().ID, channelName)
	}
}

// handleClientEvent enforces the "client events" rules: must be enabled for
// the app, must be on a private/presence channel the connection has joined,
// and must respect the accept_client_events_from setting.
func (h *Handler) handleClientEvent(c Connection, msg IncomingMessage) {
	app := c.App()
	if app.AcceptClientEventsFrom == "none" {
		return
	}
	if msg.Channel == "" {
		return
	}
	ch := h.Channels.Find(app.ID, msg.Channel)
	if ch == nil || !ch.HasSubscriber(c.ID()) {
		return
	}
	kind := classify(msg.Channel)
	if !kind.isPrivate() {
		return // client events only allowed on private/presence
	}
	if app.AcceptClientEventsFrom == "members" && !kind.isPresence() && !strings.HasPrefix(msg.Channel, "private-") {
		// "members" means must be member of a presence channel; private also ok per Reverb default
	}

	out := formatBroadcast(msg.Event, msg.Data, msg.Channel)
	ch.Broadcast(out, c.ID())
}

// formatBroadcast emits a message in the wire shape used for direct events
// (no "pusher:" prefix). data is passed through as the raw client-supplied
// blob.
func formatBroadcast(event string, data json.RawMessage, channel string) string {
	out := map[string]any{"event": event}
	if len(data) > 0 {
		// Match Pusher: data should be a string. If client sent an object,
		// re-encode it; if client sent a string, pass through.
		var s string
		if json.Unmarshal(data, &s) == nil {
			out["data"] = s
		} else {
			out["data"] = string(data)
		}
	}
	if channel != "" {
		out["channel"] = channel
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func decodeSubscribe(raw json.RawMessage) (SubscribePayload, error) {
	// Clients may send `data` as either an object or a JSON-encoded string.
	if len(raw) == 0 {
		return SubscribePayload{}, errors.New("empty data")
	}
	var p SubscribePayload
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return p, err
		}
		if err := json.Unmarshal([]byte(s), &p); err != nil {
			return p, err
		}
		return p, nil
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	return p, nil
}
