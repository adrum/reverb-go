package pusher

import (
	"encoding/json"

	"github.com/laravel/reverb-go/internal/apps"
)

// Dispatcher delivers an event from the HTTP API (or pub/sub) into channel
// broadcasts. Mirrors Laravel\Reverb\Protocols\Pusher\EventDispatcher.
type Dispatcher struct {
	Channels *ChannelManager
	Metrics  *Metrics // optional
}

// EventPayload is the normalized shape the HTTP layer and pub/sub agree on.
type EventPayload struct {
	Event    string   `json:"event"`
	Channels []string `json:"channels"`
	Data     string   `json:"data"`
	Except   string   `json:"socket_id,omitempty"`
}

// DispatchLocal broadcasts to subscribers of the given channels on the local
// node only. Returns the count of channels that had subscribers (used by
// pub/sub callers to decide whether to propagate further).
func (d *Dispatcher) DispatchLocal(app *apps.Application, ev EventPayload) {
	for _, channelName := range ev.Channels {
		ch := d.Channels.Find(app.ID, channelName)
		if ch == nil {
			// For cache channels we still want to cache even if no subscribers.
			if classify(channelName).isCache() {
				ch = d.Channels.FindOrCreate(app.ID, channelName)
			} else {
				continue
			}
		}
		message := formatEventMessage(ev.Event, ev.Data, channelName)
		n := ch.Broadcast(message, ev.Except)
		if d.Metrics != nil {
			d.Metrics.BroadcastDispatched(n)
		}
	}
}

// formatEventMessage matches the Pusher wire shape clients expect: data is a
// JSON-string (Pusher's "double-encoded" payload).
func formatEventMessage(event, data, channel string) string {
	out := map[string]any{"event": event}
	if data != "" {
		out["data"] = data // already a JSON string
	}
	if channel != "" {
		out["channel"] = channel
	}
	b, _ := json.Marshal(out)
	return string(b)
}
