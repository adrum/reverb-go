package pusher

import "sync"

// ChannelManager owns channels per application.
type ChannelManager struct {
	mu    sync.RWMutex
	byApp map[string]map[string]*Channel
	Tap   *Tap // optional broadcast observer
}

func NewChannelManager() *ChannelManager {
	return &ChannelManager{byApp: make(map[string]map[string]*Channel)}
}

func (m *ChannelManager) get(appID string) map[string]*Channel {
	if c := m.byApp[appID]; c != nil {
		return c
	}
	c := make(map[string]*Channel)
	m.byApp[appID] = c
	return c
}

// FindOrCreate returns the channel for the given (app, name), creating it if absent.
func (m *ChannelManager) FindOrCreate(appID, name string) *Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	app := m.get(appID)
	if ch, ok := app[name]; ok {
		return ch
	}
	ch := newChannel(appID, name, m.Tap)
	app[name] = ch
	return ch
}

func (m *ChannelManager) Find(appID, name string) *Channel {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if app := m.byApp[appID]; app != nil {
		return app[name]
	}
	return nil
}

// Remove drops a channel after its last subscriber leaves.
func (m *ChannelManager) Remove(appID, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if app := m.byApp[appID]; app != nil {
		delete(app, name)
	}
}

// ChannelsForConnection returns the names of channels the given socket is
// currently subscribed to in the app. Used by the admin "connections" view.
func (m *ChannelManager) ChannelsForConnection(appID, socketID string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for name, ch := range m.byApp[appID] {
		if ch.HasSubscriber(socketID) {
			out = append(out, name)
		}
	}
	return out
}

// All returns all channels for an app.
func (m *ChannelManager) All(appID string) []*Channel {
	m.mu.RLock()
	defer m.mu.RUnlock()
	app := m.byApp[appID]
	out := make([]*Channel, 0, len(app))
	for _, c := range app {
		out = append(out, c)
	}
	return out
}

// UnsubscribeAll removes a connection from every channel it's subscribed to in
// the given app. Returns broadcasts that should be emitted (presence
// member_removed events).
func (m *ChannelManager) UnsubscribeAll(appID string, conn Connection) []ChannelBroadcast {
	m.mu.RLock()
	app := m.byApp[appID]
	channels := make([]*Channel, 0, len(app))
	for _, c := range app {
		channels = append(channels, c)
	}
	m.mu.RUnlock()

	var broadcasts []ChannelBroadcast
	for _, c := range channels {
		if !c.HasSubscriber(conn.ID()) {
			continue
		}
		msg, empty := c.Unsubscribe(conn)
		if msg != "" {
			broadcasts = append(broadcasts, ChannelBroadcast{Channel: c, Message: msg, Except: conn.ID()})
		}
		if empty {
			m.Remove(appID, c.Name())
		}
	}
	return broadcasts
}

// ChannelBroadcast represents a deferred broadcast to a channel. These are
// always server-generated presence notices, so callers deliver them with
// BroadcastInternal — see Channel.BroadcastInternal.
type ChannelBroadcast struct {
	Channel *Channel
	Message string
	Except  string
}
