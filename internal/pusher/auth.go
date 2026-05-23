package pusher

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// VerifyChannelAuth replicates InteractsWithPrivateChannels::verify. The auth
// string sent by clients has the form "<app_key>:<hmac_hex>". The signed body
// is "<socket_id>:<channel_name>[:<channel_data>]".
func VerifyChannelAuth(secret, socketID, channelName, channelData, auth string) bool {
	idx := strings.Index(auth, ":")
	if idx < 0 {
		return false
	}
	want := auth[idx+1:]

	signed := socketID + ":" + channelName
	if channelData != "" {
		signed += ":" + channelData
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signed))
	got := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(got), []byte(want))
}

// HTTPSignature computes the Pusher HTTP API signature used by both pusher-php-server
// (Laravel's broadcasting layer) and the verifier on Reverb's side (see
// Protocols/Pusher/Http/Controllers/Controller.php::verifySignature).
//
// The string-to-sign is: METHOD\nPATH\nkey=value&key=value... (sorted, body_md5 included).
func HTTPSignature(secret, method, path, queryString string) string {
	signed := strings.Join([]string{method, path, queryString}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(signed))
	return hex.EncodeToString(mac.Sum(nil))
}
