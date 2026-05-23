package pubsub

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/laravel/reverb-go/internal/apps"
)

func TestApplicationRoundTrip(t *testing.T) {
	in := &apps.Application{
		ID: "local", Key: "local-key", Secret: "local-secret",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins: []string{"*"},
		MaxMessageSize: 10000,
		AcceptClientEventsFrom: "members",
		Options: map[string]any{},
	}
	s := marshalApplication(in)
	if !strings.HasPrefix(s, `O:26:"Laravel\Reverb\Application":11:{`) {
		t.Fatalf("unexpected serialization prefix: %s", s[:60])
	}
	id, err := unmarshalApplicationID(s)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if id != "local" {
		t.Fatalf("got id %q, want local", id)
	}
}

// TestApplicationPHPUnserialize pipes marshalApplication's output through a
// real `php -r 'unserialize(...)'` and verifies every property is restored
// to the exact value Go put in. This is the contract that lets a Laravel
// Reverb instance ingest a Go-emitted scaling envelope.
//
// Skips when php isn't on PATH.
func TestApplicationPHPUnserialize(t *testing.T) {
	if _, err := exec.LookPath("php"); err != nil {
		t.Skip("php not on PATH; skipping cross-runtime parity test")
	}
	maxConn := 1000
	in := &apps.Application{
		ID: "local", Key: "app-key", Secret: "app-secret",
		PingInterval: 60, ActivityTimeout: 30,
		AllowedOrigins:         []string{"*", "https://example.com"},
		MaxMessageSize:         10000,
		MaxConnections:         &maxConn,
		AcceptClientEventsFrom: "members",
		RateLimiting: &apps.RateLimiting{
			Enabled: true, MaxAttempts: 60, DecaySeconds: 60, TerminateOnLimit: false,
		},
		Options: map[string]any{"host": "reverb.test"},
	}
	serialized := marshalApplication(in)

	// Use allowed_classes=false so PHP returns an __PHP_Incomplete_Class with
	// every property preserved as a value (we don't need the real class on disk).
	// Casting to (array) exposes properties keyed by their mangled names:
	// protected => "\0*\0<name>", and the synthetic class-name field is
	// "__PHP_Incomplete_Class_Name".
	const phpProgram = `
$obj = unserialize(file_get_contents('php://stdin'), ['allowed_classes' => false]);
if (!is_object($obj)) { fwrite(STDERR, "not an object\n"); exit(1); }
$raw = (array) $obj;
$class = $raw['__PHP_Incomplete_Class_Name'] ?? null;
$props = [];
foreach ($raw as $k => $v) {
  if ($k === '__PHP_Incomplete_Class_Name') continue;
  // strip "\0*\0" (protected) or "\0Class\0" (private) prefix
  if (strlen($k) > 0 && $k[0] === "\0") {
    $end = strpos($k, "\0", 1);
    if ($end !== false) $k = substr($k, $end + 1);
  }
  $props[$k] = $v;
}
echo json_encode(['class' => $class, 'props' => $props], JSON_UNESCAPED_SLASHES);
`
	cmd := exec.Command("php", "-r", strings.TrimSpace(phpProgram))
	cmd.Stdin = strings.NewReader(serialized)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("php unserialize failed: %v\nphp output: %s\nserialized: %q", err, out, serialized)
	}

	var got struct {
		Class string         `json:"class"`
		Props map[string]any `json:"props"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode php output: %v\nraw: %s", err, out)
	}

	if got.Class != `Laravel\Reverb\Application` {
		t.Fatalf("class = %q, want Laravel\\Reverb\\Application", got.Class)
	}

	checks := map[string]any{
		"id":                     "local",
		"key":                    "app-key",
		"secret":                 "app-secret",
		"pingInterval":           float64(60),
		"activityTimeout":        float64(30),
		"maxMessageSize":         float64(10000),
		"maxConnections":         float64(1000),
		"acceptClientEventsFrom": "members",
	}
	for k, want := range checks {
		if got.Props[k] != want {
			t.Errorf("prop %s = %v (%T), want %v", k, got.Props[k], got.Props[k], want)
		}
	}

	// allowedOrigins should be a sequential array preserved in order.
	origins, ok := got.Props["allowedOrigins"].([]any)
	if !ok || len(origins) != 2 || origins[0] != "*" || origins[1] != "https://example.com" {
		t.Errorf("allowedOrigins mismatch: %#v", got.Props["allowedOrigins"])
	}

	// rateLimiting should be an associative array (decoded as map) with all four fields.
	rl, ok := got.Props["rateLimiting"].(map[string]any)
	if !ok {
		t.Fatalf("rateLimiting is %T, want map", got.Props["rateLimiting"])
	}
	if rl["enabled"] != true || rl["max_attempts"] != float64(60) ||
		rl["decay_seconds"] != float64(60) || rl["terminate_on_limit"] != false {
		t.Errorf("rateLimiting fields wrong: %#v", rl)
	}

	// options.host
	opts, _ := got.Props["options"].(map[string]any)
	if opts["host"] != "reverb.test" {
		t.Errorf("options.host = %v, want reverb.test", opts["host"])
	}

	// Round-trip: feed the same serialization back through our decoder.
	if id, err := unmarshalApplicationID(serialized); err != nil || id != "local" {
		t.Errorf("our decoder lost id: %q, err=%v", id, err)
	}
}

func TestApplicationProtectedNullClassLen(t *testing.T) {
	// Reverb's class name is exactly 26 chars (counting `\` as one byte).
	const class = `Laravel\Reverb\Application`
	if len(class) != 26 {
		t.Fatalf("class len = %d, want 26", len(class))
	}
}
