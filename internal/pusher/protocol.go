package pusher

import "encoding/json"

// IncomingMessage is the on-the-wire shape sent by Pusher clients.
//
// Note: `data` is encoded as a JSON-encoded string on the wire when sent by
// most clients (Pusher's quirk), but also occasionally as an object. Decode
// flexibly.
type IncomingMessage struct {
	Event   string          `json:"event"`
	Channel string          `json:"channel,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// SubscribePayload is the inner data payload for `pusher:subscribe`.
type SubscribePayload struct {
	Channel     string `json:"channel"`
	Auth        string `json:"auth,omitempty"`
	ChannelData string `json:"channel_data,omitempty"`
}

// formatPayload mirrors EventHandler::formatPayload — emits `pusher:<event>`,
// JSON-encodes data into a *string* field, and omits empty channel.
func formatPayload(event string, data any, channel string) string {
	return formatPayloadPrefixed("pusher:", event, data, channel)
}

func formatInternalPayload(event string, data any, channel string) string {
	return formatPayloadPrefixed("pusher_internal:", event, data, channel)
}

func formatPayloadPrefixed(prefix, event string, data any, channel string) string {
	out := map[string]any{"event": prefix + event}
	if data != nil {
		// Pusher always serializes the inner data as a JSON-encoded string.
		switch v := data.(type) {
		case string:
			if v != "" {
				out["data"] = v
			}
		case json.RawMessage:
			if len(v) > 0 {
				out["data"] = string(v)
			}
		default:
			if b, err := json.Marshal(v); err == nil && string(b) != "{}" && string(b) != "null" {
				out["data"] = string(b)
			}
		}
	}
	if channel != "" {
		out["channel"] = channel
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// errorPayload — Pusher error events use this shape: {"event": "pusher:error", "data": "{...}"}.
func errorPayload(code int, message string) string {
	return formatPayload("error", map[string]any{
		"code":    code,
		"message": message,
	}, "")
}
