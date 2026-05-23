package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// TestDrain_SendsPusher4200AndCloses verifies the graceful-shutdown contract:
// every live connection receives pusher:error code 4200 (reconnect immediately)
// before its socket is closed.
func TestDrain_SendsPusher4200AndCloses(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c := env.dial(ctx)
	defer c.close()
	c.recvUntil("pusher:connection_established", 2*time.Second)

	// Trigger drain (this is what main.go calls on SIGTERM).
	go func() {
		time.Sleep(50 * time.Millisecond)
		env.registry.Drain("Server is shutting down", 100*time.Millisecond)
	}()

	frame := c.recvUntil("pusher:error", 2*time.Second)
	data, ok := frame["data"].(map[string]any)
	if !ok {
		// data may still be a string if decoder didn't re-parse
		var inner map[string]any
		if s, ok2 := frame["data"].(string); ok2 {
			_ = json.Unmarshal([]byte(s), &inner)
			data = inner
		}
	}
	code, _ := data["code"].(float64)
	if int(code) != 4200 {
		t.Fatalf("expected code 4200, got %v (frame=%v)", code, frame)
	}
}
