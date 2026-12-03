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

// tap returns the observer the channel manager was built with. May be nil;
// every Tap method is nil-safe so call sites don't branch.
func (h *Handler) tap() *Tap {
	if h.Channels == nil {
		return nil
	}
	return h.Channels.Tap
}

// Acknowledge emits the connection_established message clients expect right
// after the WebSocket upgrade.
func (h *Handler) Acknowledge(c Connection) {
	c.Send(formatPayload("connection_established", map[string]any{
		"socket_id":        c.ID(),
		"activity_timeout": c.App().ActivityTimeout,
	}, ""))
}

// invalidMessage is what Reverb answers for anything it can't act on: a
// malformed frame, an unparsable subscribe payload, or an unknown pusher
// event. The 42xx range tells a Pusher client to reconnect immediately,
// where the 40xx we used to send told it to give up for good.
const invalidMessage = "Invalid message format"

// Handle processes one decoded incoming message.
func (h *Handler) Handle(c Connection, raw []byte) {
	var msg IncomingMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		h.tap().Emit(TapEvent{
			Kind: TapError, AppID: c.App().ID, SocketID: c.ID(),
			Message: string(raw), Detail: "malformed message: " + err.Error(),
		})
		c.Send(errorPayload(4200, invalidMessage))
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
			h.tap().Emit(TapEvent{
				Kind: TapSubscribeFailed, AppID: c.App().ID, SocketID: c.ID(),
				Message: string(msg.Data), Detail: "malformed subscribe payload: " + err.Error(),
			})
			c.Send(errorPayload(4200, invalidMessage))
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
		h.tap().Emit(TapEvent{
			Kind: TapError, AppID: c.App().ID, SocketID: c.ID(),
			Detail: "unknown pusher event: " + event,
		})
		// Reverb answers every unhandled message with the same generic error;
		// the specific reason goes to the tap, where it helps without changing
		// what the client sees.
		c.Send(errorPayload(4200, invalidMessage))
	}
}

func (h *Handler) subscribe(c Connection, p SubscribePayload) {
	ch := h.Channels.FindOrCreate(c.App().ID, p.Channel)
	success, cached, broadcast, err := ch.Subscribe(c, p.Auth, p.ChannelData)
	if err != nil {
		h.tap().Emit(TapEvent{
			Kind: TapSubscribeFailed, AppID: c.App().ID, SocketID: c.ID(),
			Channel: p.Channel, Detail: err.Error(),
		})
		// FindOrCreate ran before auth was checked, so a rejected subscribe
		// would otherwise leave an empty channel behind — visible in the
		// channel list and the admin UI as a subscriber-less ghost, and
		// creatable by any unauthenticated client. Drop it if we made it and
		// nobody else has joined since.
		if ch.Count() == 0 {
			h.Channels.Remove(c.App().ID, p.Channel)
		}
		var ae *authError
		if errors.As(err, &ae) {
			c.Send(errorPayload(ae.Code(), ae.Message()))
		} else {
			c.Send(errorPayload(4009, err.Error()))
		}
		return
	}
	h.tap().Emit(TapEvent{
		Kind: TapSubscribe, AppID: c.App().ID, SocketID: c.ID(), Channel: p.Channel,
	})
	c.Send(success)
	if cached != "" {
		c.Send(cached)
	}
	if broadcast != "" {
		// member_added goes to *others* on the channel, and must not become a
		// cache channel's stored payload.
		ch.BroadcastInternal(broadcast, c.ID())
	}
}

func (h *Handler) unsubscribe(c Connection, channelName string) {
	ch := h.Channels.Find(c.App().ID, channelName)
	if ch == nil {
		return
	}
	h.tap().Emit(TapEvent{
		Kind: TapUnsubscribe, AppID: c.App().ID, SocketID: c.ID(), Channel: channelName,
	})
	msg, empty := ch.Unsubscribe(c)
	if msg != "" {
		ch.BroadcastInternal(msg, c.ID())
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

	// Every rejection below is silent on the wire — the client gets no error
	// frame and no delivery, which is near-impossible to debug from the
	// outside. Mirror the reason to the tap instead.
	blocked := func(reason string) {
		h.tap().Emit(TapEvent{
			Kind: TapClientEventBlocked, AppID: app.ID, SocketID: c.ID(),
			Channel: msg.Channel, Message: msg.Event, Detail: reason,
		})
	}

	if app.AcceptClientEventsFrom == "none" {
		blocked("client events disabled for this app (accept_client_events_from=none)")
		return
	}
	if msg.Channel == "" {
		blocked("no channel on client event")
		return
	}
	ch := h.Channels.Find(app.ID, msg.Channel)
	if ch == nil {
		blocked("channel does not exist")
		return
	}
	if !ch.HasSubscriber(c.ID()) {
		blocked("connection is not subscribed to this channel")
		return
	}
	kind := classify(msg.Channel)
	if !kind.isPrivate() {
		blocked("client events are only allowed on private/presence channels")
		return
	}
	// "all" and "members" are deliberately equivalent. Both permit client events
	// on private and presence channels, and the HasSubscriber check above already
	// guarantees the sender is a member of the channel it is publishing to — so
	// there is nothing left for "members" to tighten. Only "none" disables client
	// events. The three values exist for config compatibility with Reverb;
	// narrowing "members" to presence-only would silently break client events on
	// private- channels for everyone, since "members" is the default.

	out := formatBroadcast(msg.Event, msg.Data, msg.Channel)
	// Emitted before the fan-out so the inspector shows cause (this socket sent
	// it) immediately above effect (the resulting TapBroadcast).
	h.tap().Emit(TapEvent{
		Kind: TapClientEvent, AppID: app.ID, SocketID: c.ID(),
		Channel: msg.Channel, Message: out,
	})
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
