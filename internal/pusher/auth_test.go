package pusher

import "testing"

// Fixtures were computed by running PHP's hash_hmac('sha256', ...) (which is
// bit-exact HMAC-SHA256) and verified against openssl. See README in this
// package for the regeneration commands.

func TestVerifyChannelAuth_PrivateChannel(t *testing.T) {
	const (
		secret   = "secret"
		socketID = "1234.1234"
		channel  = "private-foo"
		// pusher-php-server: hash_hmac('sha256', "1234.1234:private-foo", "secret")
		want = "405d6221ea7ad9a9fccbd0e8057216b3ca28ec5bcb337399fdd12c8cb6eb1d8f"
	)
	// Auth header arriving from a Laravel auth controller has the shape
	// "<app_key>:<hmac>". The key prefix is ignored by VerifyChannelAuth.
	auth := "appkey:" + want
	if !VerifyChannelAuth(secret, socketID, channel, "", auth) {
		t.Fatalf("private channel HMAC did not validate")
	}

	// Tampered HMAC must fail.
	if VerifyChannelAuth(secret, socketID, channel, "", "appkey:"+flipFirst(want)) {
		t.Fatalf("tampered HMAC validated")
	}

	// Missing colon separator must fail (matches Str::after behavior).
	if VerifyChannelAuth(secret, socketID, channel, "", want) {
		t.Fatalf("auth without key prefix should fail")
	}
}

func TestVerifyChannelAuth_PresenceChannel(t *testing.T) {
	const (
		secret      = "secret"
		socketID    = "1234.1234"
		channel     = "presence-foo"
		channelData = `{"user_id":"42","user_info":{"name":"Bob"}}`
		want        = "9b4685f87b701aa07384a5109abc0da89f480fb5c66f2da0eec2c032f45d1ee7"
	)
	if !VerifyChannelAuth(secret, socketID, channel, channelData, "appkey:"+want) {
		t.Fatalf("presence channel HMAC did not validate")
	}
	// Same auth without channel_data must fail — presence channels sign over data.
	if VerifyChannelAuth(secret, socketID, channel, "", "appkey:"+want) {
		t.Fatalf("presence HMAC validated without channel_data")
	}
}

func TestHTTPSignature_PusherCanonicalExample(t *testing.T) {
	// From the Pusher HTTP API docs "Worked Authentication Example":
	// https://pusher.com/docs/channels/library_auth_reference/rest-api
	const (
		method = "POST"
		path   = "/apps/3/events"
		// Sorted query string with body_md5 already inserted, auth_signature stripped.
		qs     = "auth_key=278d425bdf160c739803&auth_timestamp=1353088179&auth_version=1.0&body_md5=ec365a775a4cd0599faeb73354201b6f"
		secret = "7ad3773142a6692b25b8"
		want   = "da454824c97ba181a32ccc17a72625ba02771f50b50e1e7430e47a1f3f457e6c"
	)
	got := HTTPSignature(secret, method, path, qs)
	if got != want {
		t.Fatalf("HTTP signature mismatch\n got: %s\nwant: %s", got, want)
	}
}

func flipFirst(s string) string {
	if len(s) == 0 {
		return s
	}
	b := []byte(s)
	if b[0] == '0' {
		b[0] = '1'
	} else {
		b[0] = '0'
	}
	return string(b)
}
