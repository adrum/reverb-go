package pubsub

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// Format selects the on-wire encoding for the scaling channel.
type Format string

const (
	// FormatJSON is the homogeneous Go-cluster format: app referenced by ID.
	FormatJSON Format = "json"
	// FormatPHP matches Laravel Reverb's native wire format: JSON envelope
	// with `application` PHP-serialized. Enables mixed PHP/Go clusters.
	FormatPHP Format = "php"
)

// Codec encodes and decodes the pub/sub envelope.
type Codec interface {
	Encode(env Envelope) ([]byte, error)
	Decode(raw []byte, apps apps.Store) (*Envelope, *apps.Application, error)
}

// Envelope is the normalized pub/sub message used internally.
type Envelope struct {
	Type    string              // "message" | "terminate"
	App     *apps.Application   // resolved application
	Payload pusher.EventPayload // valid for type=="message"
	UserID  string              // valid for type=="terminate"
}

// --- JSON codec (Go-native) ----------------------------------------------

type jsonCodec struct{}

func (jsonCodec) Encode(env Envelope) ([]byte, error) {
	w := struct {
		Type    string              `json:"type"`
		AppID   string              `json:"app_id"`
		Payload pusher.EventPayload `json:"payload,omitempty"`
		UserID  string              `json:"user_id,omitempty"`
	}{Type: env.Type, AppID: env.App.ID, Payload: env.Payload, UserID: env.UserID}
	return json.Marshal(w)
}

func (jsonCodec) Decode(raw []byte, am apps.Store) (*Envelope, *apps.Application, error) {
	var w struct {
		Type    string              `json:"type"`
		AppID   string              `json:"app_id"`
		Payload pusher.EventPayload `json:"payload"`
		UserID  string              `json:"user_id"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, nil, err
	}
	app, err := am.FindByID(w.AppID)
	if err != nil {
		return nil, nil, fmt.Errorf("unknown app %q", w.AppID)
	}
	return &Envelope{Type: w.Type, App: app, Payload: w.Payload, UserID: w.UserID}, app, nil
}

// --- PHP codec (Laravel-compatible) --------------------------------------

// phpEventPayload mirrors the array Reverb's EventDispatcher::dispatch builds
// for the `payload` field. `data` is the user's already-JSON-encoded blob.
type phpEventPayload struct {
	Event    string   `json:"event"`
	Channels []string `json:"channels,omitempty"`
	Channel  string   `json:"channel,omitempty"`
	Data     string   `json:"data"`
}

type phpCodec struct{}

func (phpCodec) Encode(env Envelope) ([]byte, error) {
	switch env.Type {
	case "message":
		payload := phpEventPayload{
			Event:    env.Payload.Event,
			Channels: env.Payload.Channels,
			Data:     env.Payload.Data,
		}
		w := map[string]any{
			"type":        "message",
			"application": marshalApplication(env.App),
			"payload":     payload,
		}
		if env.Payload.Except != "" {
			w["socket_id"] = env.Payload.Except
		}
		return json.Marshal(w)
	case "terminate":
		w := map[string]any{
			"type":        "terminate",
			"application": marshalApplication(env.App),
			"payload":     map[string]string{"user_id": env.UserID},
		}
		return json.Marshal(w)
	default:
		return nil, fmt.Errorf("phpCodec: unknown type %q", env.Type)
	}
}

func (phpCodec) Decode(raw []byte, am apps.Store) (*Envelope, *apps.Application, error) {
	var w struct {
		Type        string          `json:"type"`
		Application string          `json:"application"`
		Payload     json.RawMessage `json:"payload"`
		SocketID    string          `json:"socket_id"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, nil, err
	}
	if w.Application == "" {
		return nil, nil, errors.New("phpCodec: missing application")
	}
	appID, err := unmarshalApplicationID(w.Application)
	if err != nil {
		return nil, nil, fmt.Errorf("phpCodec: %w", err)
	}
	app, err := am.FindByID(appID)
	if err != nil {
		return nil, nil, fmt.Errorf("phpCodec: unknown app %q", appID)
	}

	env := &Envelope{Type: w.Type, App: app}
	switch w.Type {
	case "message":
		var p phpEventPayload
		if err := json.Unmarshal(w.Payload, &p); err != nil {
			return nil, nil, err
		}
		channels := p.Channels
		if len(channels) == 0 && p.Channel != "" {
			channels = []string{p.Channel}
		}
		env.Payload = pusher.EventPayload{
			Event:    p.Event,
			Channels: channels,
			Data:     p.Data,
			Except:   w.SocketID,
		}
	case "terminate":
		var p struct {
			UserID string `json:"user_id"`
		}
		if err := json.Unmarshal(w.Payload, &p); err != nil {
			return nil, nil, err
		}
		env.UserID = p.UserID
	}
	return env, app, nil
}

// CodecFor returns the codec for the named format.
func CodecFor(f Format) (Codec, error) {
	switch f {
	case "", FormatJSON:
		return jsonCodec{}, nil
	case FormatPHP:
		return phpCodec{}, nil
	}
	return nil, fmt.Errorf("unknown pubsub format %q (want json or php)", f)
}
