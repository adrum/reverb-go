package pusher

import (
	"encoding/json"
	"strings"
	"sync"
)

// channelKind classifies a channel name per Pusher's prefix conventions.
type channelKind int

const (
	kindPublic channelKind = iota
	kindPublicCache
	kindPrivate
	kindPrivateCache
	kindPresence
	kindPresenceCache
)

// classify maps a channel name to its kind, matching Reverb's ChannelBroker.
// Order matters: the cache variants are checked before their plain forms.
func classify(name string) channelKind {
	switch {
	case strings.HasPrefix(name, "private-encrypted-"):
		return kindPrivate // treat same as private for routing; payload is opaque
	case strings.HasPrefix(name, "private-cache-"):
		return kindPrivateCache
	case strings.HasPrefix(name, "private-"):
		return kindPrivate
	case strings.HasPrefix(name, "presence-cache-"):
		return kindPresenceCache
	case strings.HasPrefix(name, "presence-"):
		return kindPresence
	case strings.HasPrefix(name, "cache-"):
		// Public: a bare cache- channel needs no auth, exactly like any other
		// public channel. Only the private- and presence- cache variants do.
		return kindPublicCache
	default:
		return kindPublic
	}
}

func (k channelKind) isPrivate() bool {
	return k == kindPrivate || k == kindPrivateCache || k == kindPresence || k == kindPresenceCache
}
func (k channelKind) isPresence() bool {
	return k == kindPresence || k == kindPresenceCache
}
func (k channelKind) isCache() bool {
	return k == kindPublicCache || k == kindPrivateCache || k == kindPresenceCache
}

// subscriber tracks per-connection state on a channel.
//
// A presence user_id is kept twice: userID is the canonical string used as a
// map key for member dedup and lookups, and userIDRaw is the exact JSON the
// client sent. Reverb echoes the client's own type back — ids come out as
// [1,"2"] when one member joined with a number and another with a string —
// so collapsing everything to a string would break a front end comparing
// member.id === 1, and would round a user_id too large for a float64.
type subscriber struct {
	conn       Connection
	userID     string
	userIDRaw  json.RawMessage
	userInfo   json.RawMessage
	channelRaw string // the channel_data as sent, echoed in member_added
}

// Channel is a single named channel. Safe for concurrent use.
type Channel struct {
	mu       sync.RWMutex
	name     string
	appID    string
	kind     channelKind
	subs     map[string]*subscriber // socketID -> subscriber
	cache    string                 // last broadcast payload, for cache channels
	hasCache bool
	tap      *Tap // optional broadcast observer
}

func newChannel(appID, name string, tap *Tap) *Channel {
	return &Channel{appID: appID, name: name, kind: classify(name), subs: make(map[string]*subscriber), tap: tap}
}

func (c *Channel) Name() string { return c.name }

// Subscribe adds a connection. Returns the response payload to send back to
// the subscriber (subscription_succeeded), an optional cached payload to
// replay, and the broadcast payload for presence channels (member_added).
//
// Returns an error string ("auth", "data") on validation failure; the caller
// turns these into pusher:error events with the correct code.
func (c *Channel) Subscribe(conn Connection, auth, data string) (success, cached, broadcast string, err error) {
	if c.kind.isPrivate() {
		if !VerifyChannelAuth(conn.App().Secret, conn.ID(), c.name, data, auth) {
			return "", "", "", &authError{code: 4009, msg: "Connection is unauthorized"}
		}
	}

	sub := &subscriber{conn: conn}
	var presenceData map[string]json.RawMessage
	if c.kind.isPresence() && data != "" {
		// Decoded as raw messages so the exact bytes of user_id survive — a
		// detour through float64 would round a large integer id.
		if err := json.Unmarshal([]byte(data), &presenceData); err != nil {
			return "", "", "", &authError{code: 4000, msg: "Invalid channel_data"}
		}
		if uid, ok := presenceData["user_id"]; ok {
			sub.userIDRaw = uid
			sub.userID = canonicalUserID(uid)
		}
		sub.userInfo = presenceData["user_info"]
		sub.channelRaw = data
	}

	c.mu.Lock()
	alreadyHadUser := false
	if c.kind.isPresence() && sub.userID != "" {
		for _, s := range c.subs {
			if s.userID == sub.userID {
				alreadyHadUser = true
				break
			}
		}
	}
	c.subs[conn.ID()] = sub
	cacheCopy := c.cache
	hasCacheCopy := c.hasCache
	c.mu.Unlock()

	// Build subscription_succeeded response.
	successData := map[string]any{}
	if c.kind.isPresence() {
		successData = map[string]any{"presence": c.presenceSnapshot()}
	}
	success = formatInternalPayload("subscription_succeeded", successData, c.name)

	// Cache channels: replay last payload or emit cache_miss.
	if c.kind.isCache() {
		if hasCacheCopy {
			cached = cacheCopy
		} else {
			cached = formatPayload("cache_miss", nil, c.name)
		}
	}

	// Presence member_added is broadcast to *other* subscribers.
	if c.kind.isPresence() && !alreadyHadUser && sub.userID != "" {
		// The channel_data is echoed exactly as sent, which is both what
		// Reverb does and the only way the member's own types survive.
		broadcast = string(mustJSON(map[string]any{
			"event":   "pusher_internal:member_added",
			"data":    sub.channelRaw,
			"channel": c.name,
		}))
	}
	return success, cached, broadcast, nil
}

// Unsubscribe removes a connection. Returns a member_removed broadcast for
// presence channels if the user's last connection has left.
func (c *Channel) Unsubscribe(conn Connection) (broadcast string, removed bool) {
	c.mu.Lock()
	sub, ok := c.subs[conn.ID()]
	if !ok {
		c.mu.Unlock()
		return "", false
	}
	delete(c.subs, conn.ID())
	empty := len(c.subs) == 0

	var userStillSubscribed bool
	if c.kind.isPresence() && sub.userID != "" {
		for _, s := range c.subs {
			if s.userID == sub.userID {
				userStillSubscribed = true
				break
			}
		}
	}
	c.mu.Unlock()

	if c.kind.isPresence() && sub.userID != "" && !userStillSubscribed {
		broadcast = string(mustJSON(map[string]any{
			"event":   "pusher_internal:member_removed",
			"data":    string(mustJSON(map[string]json.RawMessage{"user_id": sub.userIDRaw})),
			"channel": c.name,
		}))
	}
	return broadcast, empty
}

// Broadcast sends a JSON-encoded message to all subscribers, optionally
// excluding one (used to honor the `socket_id` parameter on event publishing).
// Returns the number of recipients the message was delivered to.
func (c *Channel) Broadcast(message string, exceptSocketID string) int {
	return c.broadcast(message, exceptSocketID, true)
}

// BroadcastInternal delivers a message the server generated itself — presence
// member_added and member_removed — without disturbing a cache channel's
// stored payload. On a presence-cache channel, member churn would otherwise
// overwrite the last real event, so a late subscriber would be replayed
// somebody's arrival instead of the state it subscribed for.
//
// Reverb draws the same line by call path rather than by event name, so an
// event published through the API is cached whatever it is called.
func (c *Channel) BroadcastInternal(message string, exceptSocketID string) int {
	return c.broadcast(message, exceptSocketID, false)
}

func (c *Channel) broadcast(message string, exceptSocketID string, cacheable bool) int {
	c.mu.RLock()
	subs := make([]*subscriber, 0, len(c.subs))
	for _, s := range c.subs {
		if s.conn.ID() == exceptSocketID {
			continue
		}
		subs = append(subs, s)
	}
	c.mu.RUnlock()
	for _, s := range subs {
		s.conn.Send(message)
	}

	if cacheable && c.kind.isCache() {
		c.mu.Lock()
		c.cache = message
		c.hasCache = true
		c.mu.Unlock()
	}
	if c.tap != nil {
		c.tap.Publish(c.appID, c.name, message)
	}
	return len(subs)
}

// UserIDForConnection returns the presence user_id this socket subscribed
// with, in its original JSON form, or nil on a channel with no member data.
func (c *Channel) UserIDForConnection(socketID string) json.RawMessage {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if s, ok := c.subs[socketID]; ok {
		return s.userIDRaw
	}
	return nil
}

func (c *Channel) HasSubscriber(socketID string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.subs[socketID]
	return ok
}

func (c *Channel) IsPresence() bool { return c.kind.isPresence() }
func (c *Channel) IsCache() bool    { return c.kind.isCache() }

// Subscribers returns a snapshot of all subscribers' connections.
func (c *Channel) Subscribers() []Connection {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Connection, 0, len(c.subs))
	for _, s := range c.subs {
		out = append(out, s.conn)
	}
	return out
}

func (c *Channel) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.subs)
}

// presenceSnapshot is the {count, ids, hash} block sent on subscription_succeeded.
// Caller must NOT hold the channel lock (we take RLock here).
func (c *Channel) presenceSnapshot() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// hash is a JSON object, so its keys are strings whatever the id's own
	// type; ids is an array and keeps each member's type as sent.
	seen := make(map[string]json.RawMessage, len(c.subs))
	ids := make([]json.RawMessage, 0, len(c.subs))
	for _, s := range c.subs {
		if s.userID == "" {
			continue
		}
		if _, dup := seen[s.userID]; dup {
			continue
		}
		info := s.userInfo
		if len(info) == 0 {
			info = json.RawMessage("null")
		}
		seen[s.userID] = info
		ids = append(ids, s.userIDRaw)
	}
	return map[string]any{
		"count": len(ids),
		"ids":   ids,
		"hash":  seen,
	}
}

// canonicalUserID reduces a raw JSON user_id to the string used as a map key.
// A quoted string loses its quotes; anything else is used verbatim, so the
// number 1 and the string "1" collide — exactly as they do in Reverb, where
// both end up as the same PHP array key.
func canonicalUserID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// ConnectionsForUser returns all connections subscribed to this presence
// channel whose channel_data.user_id equals the given value. Used by
// `users/{id}/terminate_connections`.
func (c *Channel) ConnectionsForUser(userID string) []Connection {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []Connection
	for _, s := range c.subs {
		if s.userID == userID {
			out = append(out, s.conn)
		}
	}
	return out
}

// UserIDs returns the set of distinct presence user IDs (used by the
// presence-users HTTP endpoint).
func (c *Channel) UserIDs() []json.RawMessage {
	c.mu.RLock()
	defer c.mu.RUnlock()
	seen := make(map[string]struct{}, len(c.subs))
	out := make([]json.RawMessage, 0, len(c.subs))
	for _, s := range c.subs {
		if s.userID == "" {
			continue
		}
		if _, dup := seen[s.userID]; dup {
			continue
		}
		seen[s.userID] = struct{}{}
		out = append(out, s.userIDRaw)
	}
	return out
}

// authError carries a Pusher error code through the subscribe path.
type authError struct {
	code int
	msg  string
}

func (e *authError) Error() string   { return e.msg }
func (e *authError) Code() int       { return e.code }
func (e *authError) Message() string { return e.msg }

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
