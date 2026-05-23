package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/laravel/reverb-go/internal/apps"
	"github.com/laravel/reverb-go/internal/pusher"
)

// TestVerifyPusherSignature_FromPHPServer feeds the http.Server the exact
// shape of request that pusher-php-server (used by Laravel's broadcasting
// driver) emits, and asserts our verifier accepts it.
//
// Fixture regenerated with:
//
//	body='{"name":"foo","channels":["my-channel"],"data":"{\"hello\":\"world\"}"}'
//	body_md5=$(printf "%s" "$body" | md5)
//	qs="auth_key=app-key&auth_timestamp=1700000000&auth_version=1.0&body_md5=${body_md5}"
//	printf "POST\n/apps/local/events\n${qs}" | openssl dgst -sha256 -hmac "app-secret"
func TestVerifyPusherSignature_FromPHPServer(t *testing.T) {
	const (
		body  = `{"name":"foo","channels":["my-channel"],"data":"{\"hello\":\"world\"}"}`
		sig   = "3815affc5a71c195dedbbccdc4e35cd953d2936770d0297d9fe448fb0cd47b50"
		query = "auth_key=app-key&auth_timestamp=1700000000&auth_version=1.0&auth_signature=" + sig
	)

	req := httptest.NewRequest(http.MethodPost,
		"http://reverb/apps/local/events?"+query, bytes.NewBufferString(body))
	if !verifyPusherSignature(req, []byte(body), "app-secret", "/apps/local/events") {
		t.Fatalf("verifier rejected valid pusher-php-server signature")
	}

	// Tampered body must invalidate.
	if verifyPusherSignature(req, []byte(body+" "), "app-secret", "/apps/local/events") {
		t.Fatalf("verifier accepted tampered body")
	}

	// Wrong secret must invalidate.
	if verifyPusherSignature(req, []byte(body), "wrong-secret", "/apps/local/events") {
		t.Fatalf("verifier accepted wrong secret")
	}
}

// TestHTTPServer_EventsRoute_EndToEnd drives the dispatcher through the actual
// http.ServeMux route, using a real Application + ChannelManager. We assert
// the dispatcher saw the event by checking it lands on a subscribed channel.
func TestHTTPServer_EventsRoute_EndToEnd(t *testing.T) {
	app := &apps.Application{
		ID: "local", Key: "app-key", Secret: "app-secret",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins: []string{"*"}, MaxMessageSize: 10000,
		AcceptClientEventsFrom: "members",
	}
	am := apps.NewManager([]*apps.Application{app})
	channels := pusher.NewChannelManager()
	registry := pusher.NewRegistry()
	disp := &pusher.Dispatcher{Channels: channels}

	// Plant a fake subscriber so we can observe the broadcast.
	conn := &fakeConn{id: "1.1", app: app, sent: make(chan string, 4)}
	ch := channels.FindOrCreate(app.ID, "my-channel")
	if _, _, _, err := ch.Subscribe(conn, "", ""); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h := &HTTPServer{
		Apps: am, Channels: channels, Registry: registry, Dispatcher: disp,
	}

	const (
		body  = `{"name":"foo","channels":["my-channel"],"data":"{\"hello\":\"world\"}"}`
		sig   = "3815affc5a71c195dedbbccdc4e35cd953d2936770d0297d9fe448fb0cd47b50"
		query = "auth_key=app-key&auth_timestamp=1700000000&auth_version=1.0&auth_signature=" + sig
	)
	req := httptest.NewRequest(http.MethodPost,
		"http://reverb/apps/local/events?"+query, bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	h.dispatchAPI(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	select {
	case msg := <-conn.sent:
		want := `{"channel":"my-channel","data":"{\"hello\":\"world\"}","event":"foo"}`
		if msg != want {
			t.Fatalf("broadcast mismatch\n got: %s\nwant: %s", msg, want)
		}
	default:
		t.Fatalf("no broadcast delivered to subscriber")
	}
}
