package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/config"
	"github.com/laravel/reverb-go/internal/pubsub"
	"github.com/laravel/reverb-go/internal/pusher"
)

// node is a single self-contained reverb-go instance: its own
// ChannelManager + Registry, sharing the application set and Redis with peers.
type node struct {
	app      *apps.Application
	server   *httptest.Server
	channels *pusher.ChannelManager
	registry *pusher.Registry
	driver   *pubsub.Driver
}

func newNode(t *testing.T, app *apps.Application, redisAddr string, format pubsub.Format) *node {
	t.Helper()
	am := apps.NewManager([]*apps.Application{app})
	channels := pusher.NewChannelManager()
	registry := pusher.NewRegistry()
	disp := &pusher.Dispatcher{Channels: channels}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	host, portStr, _ := strings.Cut(redisAddr, ":")
	port, _ := strconv.Atoi(portStr)
	driver, err := pubsub.New(config.Scaling{
		Enabled: true, Channel: "reverb-test",
		Host: host, Port: port, Database: 0,
	}, format, am, disp, channels, registry, log)
	if err != nil {
		t.Fatalf("pubsub.New: %v", err)
	}
	if err := driver.Start(context.Background()); err != nil {
		t.Fatalf("driver.Start: %v", err)
	}
	t.Cleanup(func() { _ = driver.Close() })

	ws := &WSServer{Apps: am, Handler: pusher.NewHandler(channels), Channels: channels, Registry: registry, Log: log}
	httpAPI := &HTTPServer{Apps: am, Channels: channels, Registry: registry, Dispatcher: disp, Publisher: driver, Log: log}

	mux := http.NewServeMux()
	mux.Handle("/app/", ws.HTTPHandler())
	mux.Handle("/apps/", httpAPI.Mux())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &node{app: app, server: srv, channels: channels, registry: registry, driver: driver}
}

// TestRedis_CrossNodeBroadcast spins up two reverb-go nodes pointing at the
// same Redis. A WebSocket client subscribes on node A. We publish to node B's
// HTTP API. Node B fans the event over Redis pub/sub; node A receives it and
// delivers to the local subscriber.
//
// This is the scaling guarantee the cluster relies on.
func TestRedis_CrossNodeBroadcast(t *testing.T) {
	for _, format := range []pubsub.Format{pubsub.FormatJSON, pubsub.FormatPHP} {
		t.Run(string(format), func(t *testing.T) {
			mr := miniredis.RunT(t)

			app := &apps.Application{
				ID: "local", Key: "app-key", Secret: "app-secret",
				PingInterval: 60, ActivityTimeout: 30,
				AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
				AcceptClientEventsFrom: "members",
			}
			nodeA := newNode(t, app, mr.Addr(), format)
			nodeB := newNode(t, app, mr.Addr(), format)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// Client connects to node A and subscribes.
			envA := &testEnv{t: t, app: app, server: nodeA.server, channels: nodeA.channels, registry: nodeA.registry}
			c := envA.dial(ctx)
			defer c.close()
			c.recvUntil("pusher:connection_established", 2*time.Second)
			c.send(`{"event":"pusher:subscribe","data":{"channel":"public-room"}}`)
			c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

			// Publish via node B's HTTP API.
			envB := &testEnv{t: t, app: app, server: nodeB.server, channels: nodeB.channels, registry: nodeB.registry}
			publishEvent(t, envB, "public-room", "cross-node", `{"from":"node-b"}`)

			// Node A's subscriber should receive the broadcast via Redis.
			frame := c.recvUntil("cross-node", 2*time.Second)
			if frame["channel"] != "public-room" {
				t.Fatalf("frame on wrong channel: %v", frame)
			}
			data := frame["data"].(map[string]any)
			if data["from"] != "node-b" {
				t.Fatalf("payload mismatch: %v", data)
			}
		})
	}
}

// TestRedis_CrossNodeTerminate verifies that POSTing to
// /apps/{id}/users/{userID}/terminate_connections on node B disconnects a
// presence-channel subscriber on node A.
func TestRedis_CrossNodeTerminate(t *testing.T) {
	mr := miniredis.RunT(t)

	app := &apps.Application{
		ID: "local", Key: "app-key", Secret: "app-secret",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
		AcceptClientEventsFrom: "members",
	}
	nodeA := newNode(t, app, mr.Addr(), pubsub.FormatJSON)
	nodeB := newNode(t, app, mr.Addr(), pubsub.FormatJSON)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	envA := &testEnv{t: t, app: app, server: nodeA.server, channels: nodeA.channels, registry: nodeA.registry}
	c := envA.dial(ctx)
	hello := c.recvUntil("pusher:connection_established", 2*time.Second)
	socketID := hello["data"].(map[string]any)["socket_id"].(string)

	channelData := `{"user_id":"alice","user_info":{"name":"Alice"}}`
	auth := app.Key + ":" + channelHMAC(app.Secret, socketID+":presence-room", channelData)
	subscribePresence(c, auth, channelData)
	c.recvUntil("pusher_internal:subscription_succeeded", 2*time.Second)

	// Wait briefly so node B's pub/sub subscriber catches up before we publish.
	time.Sleep(100 * time.Millisecond)

	// POST terminate to node B. Node A's subscriber should be disconnected.
	envB := &testEnv{t: t, app: app, server: nodeB.server, channels: nodeB.channels, registry: nodeB.registry}
	terminate(t, envB, "alice")

	// Confirm the connection on node A was closed.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if nodeA.registry.Count(app.ID) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("connection on node A not terminated after cross-node terminate request")
}

func terminate(t *testing.T, env *testEnv, userID string) {
	t.Helper()
	// Empty body → verifier signs without body_md5 (matches pusher-php-server).
	qs := "auth_key=" + env.app.Key + "&auth_timestamp=" + nowUnix() + "&auth_version=1.0"
	path := "/apps/" + env.app.ID + "/users/" + userID + "/terminate_connections"
	sig := pusher.HTTPSignature(env.app.Secret, "POST", path, qs)
	url := env.server.URL + path + "?" + qs + "&auth_signature=" + sig
	resp, err := http.Post(url, "application/json", bytesReader(nil))
	if err != nil {
		t.Fatalf("terminate: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("terminate status=%d body=%s", resp.StatusCode, b)
	}
}
