// Package pubsub implements Reverb's "scaling" driver. When enabled, every
// node publishes incoming HTTP-API events to a shared Redis channel and
// subscribes to that channel to receive events from peer nodes.
//
// Two wire formats are supported, chosen at startup via --pubsub-format:
//
//   - json (default): Go-native, JSON envelope referencing the app by ID.
//     Requires every node in the cluster to be reverb-go.
//   - php: matches Laravel\Reverb\Protocols\Pusher\EventDispatcher's format —
//     JSON envelope with `application` PHP-serialized. Enables mixed clusters
//     where some nodes are the PHP Reverb and some are reverb-go.
package pubsub

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/config"
	"github.com/laravel/reverb-go/internal/pusher"
	"github.com/redis/go-redis/v9"
)

type Driver struct {
	channel string
	client  *redis.Client
	pubsub  *redis.PubSub
	apps    apps.Store
	disp    *pusher.Dispatcher
	chans   *pusher.ChannelManager
	reg     *pusher.Registry
	codec   Codec
	log     *slog.Logger
}

func New(cfg config.Scaling, format Format, am apps.Store, disp *pusher.Dispatcher, chans *pusher.ChannelManager, reg *pusher.Registry, log *slog.Logger) (*Driver, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	codec, err := CodecFor(format)
	if err != nil {
		return nil, err
	}
	opt := &redis.Options{
		Addr:     fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Username: cfg.Username,
		Password: cfg.Password,
		DB:       cfg.Database,
	}
	if cfg.RedisURL != "" {
		parsed, err := redis.ParseURL(cfg.RedisURL)
		if err != nil {
			return nil, fmt.Errorf("parse REDIS_URL: %w", err)
		}
		opt = parsed
	}
	return &Driver{
		channel: cfg.Channel,
		client:  redis.NewClient(opt),
		apps:    am,
		disp:    disp,
		chans:   chans,
		reg:     reg,
		codec:   codec,
		log:     log,
	}, nil
}

// Start subscribes to the configured Redis channel and dispatches incoming
// messages to the local node. Returns when ctx is canceled.
func (d *Driver) Start(ctx context.Context) error {
	d.pubsub = d.client.Subscribe(ctx, d.channel)
	ch := d.pubsub.Channel()

	go func() {
		for msg := range ch {
			if err := d.handle([]byte(msg.Payload)); err != nil {
				d.log.Warn("pubsub handle failed", "err", err)
			}
		}
	}()
	return nil
}

func (d *Driver) Close() error {
	if d.pubsub != nil {
		_ = d.pubsub.Close()
	}
	return d.client.Close()
}

func (d *Driver) handle(raw []byte) error {
	env, app, err := d.codec.Decode(raw, d.apps)
	if err != nil {
		return err
	}
	switch env.Type {
	case "message":
		d.disp.DispatchLocal(app, env.Payload)
	case "terminate":
		d.terminateLocal(app, env.UserID)
	}
	return nil
}

// terminateLocal disconnects every local connection bound to the given
// presence user_id in any presence channel of the application.
func (d *Driver) terminateLocal(app *apps.Application, userID string) {
	if userID == "" {
		return
	}
	seen := make(map[string]struct{})
	for _, ch := range d.chans.All(app.ID) {
		if !ch.IsPresence() {
			continue
		}
		for _, conn := range ch.ConnectionsForUser(userID) {
			if _, dup := seen[conn.ID()]; dup {
				continue
			}
			seen[conn.ID()] = struct{}{}
			conn.Disconnect()
		}
	}
}

// --- pusher.NodePublisher implementation ---------------------------------

func (d *Driver) Publish(app *apps.Application, ev pusher.EventPayload) error {
	if d == nil {
		return nil
	}
	b, err := d.codec.Encode(Envelope{Type: "message", App: app, Payload: ev})
	if err != nil {
		return err
	}
	return d.client.Publish(context.Background(), d.channel, b).Err()
}

func (d *Driver) PublishTerminate(app *apps.Application, userID string) error {
	if d == nil {
		return nil
	}
	b, err := d.codec.Encode(Envelope{Type: "terminate", App: app, UserID: userID})
	if err != nil {
		return err
	}
	return d.client.Publish(context.Background(), d.channel, b).Err()
}
