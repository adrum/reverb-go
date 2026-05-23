package apps

import (
	"errors"
	"sync"
)

// Application mirrors Laravel\Reverb\Application. Field semantics follow the
// PHP class so that Laravel-side configuration and HMAC computation match.
type Application struct {
	ID                     string         `json:"app_id" yaml:"app_id"`
	Key                    string         `json:"key" yaml:"key"`
	Secret                 string         `json:"secret" yaml:"secret"`
	PingInterval           int            `json:"ping_interval" yaml:"ping_interval"`
	ActivityTimeout        int            `json:"activity_timeout" yaml:"activity_timeout"`
	AllowedOrigins         []string       `json:"allowed_origins" yaml:"allowed_origins"`
	MaxMessageSize         int            `json:"max_message_size" yaml:"max_message_size"`
	MaxConnections         *int           `json:"max_connections,omitempty" yaml:"max_connections,omitempty"`
	AcceptClientEventsFrom string         `json:"accept_client_events_from" yaml:"accept_client_events_from"`
	RateLimiting           *RateLimiting  `json:"rate_limiting,omitempty" yaml:"rate_limiting,omitempty"`
	Options                map[string]any `json:"options,omitempty" yaml:"options,omitempty"`

	// Source records where this app came from: "config" (env/YAML/Laravel,
	// read-only in the admin UI) or "db" (mutable). Not persisted; assigned
	// by whichever Store loaded the entry.
	Source string `json:"source,omitempty" yaml:"-"`
}

// RateLimiting mirrors Reverb's `rate_limiting` config block. Semantics: at
// most MaxAttempts client messages per DecaySeconds window per connection;
// if TerminateOnLimit, exceeding closes the socket.
type RateLimiting struct {
	Enabled          bool `json:"enabled" yaml:"enabled"`
	MaxAttempts      int  `json:"max_attempts" yaml:"max_attempts"`
	DecaySeconds     int  `json:"decay_seconds" yaml:"decay_seconds"`
	TerminateOnLimit bool `json:"terminate_on_limit" yaml:"terminate_on_limit"`
}

func (a *Application) UsesRateLimiting() bool {
	return a.RateLimiting != nil && a.RateLimiting.Enabled
}

func (a *Application) HasMaxConnectionLimit() bool {
	return a.MaxConnections != nil
}

// IsConfigBacked reports whether the app came from a static config source and
// therefore cannot be edited via the admin UI.
func (a *Application) IsConfigBacked() bool {
	return a.Source == "config"
}

var (
	// ErrUnknownApp matches Reverb's InvalidApplication exception path.
	ErrUnknownApp = errors.New("invalid application")
	// ErrReadOnly is returned when the admin UI tries to mutate a config-backed app.
	ErrReadOnly = errors.New("application is config-backed and cannot be modified")
	// ErrDuplicate is returned when an app ID or key conflicts with an existing entry.
	ErrDuplicate = errors.New("application id or key already exists")
)

// Store is the full read/write surface used by both the runtime (which only
// reads) and the admin UI (which also creates/updates/deletes).
type Store interface {
	FindByID(id string) (*Application, error)
	FindByKey(key string) (*Application, error)
	All() []*Application
	Create(a *Application) error
	Update(a *Application) error
	Delete(id string) error
}

// Manager is the in-memory store backing config-sourced apps. It implements
// Store but rejects writes unless the caller passed apps marked Source != "config".
type Manager struct {
	mu    sync.RWMutex
	byID  map[string]*Application
	byKey map[string]*Application
}

// NewManager builds a static manager from the given apps. Each app's Source
// defaults to "config" if blank.
func NewManager(apps []*Application) *Manager {
	m := &Manager{byID: make(map[string]*Application), byKey: make(map[string]*Application)}
	for _, a := range apps {
		if a.Source == "" {
			a.Source = "config"
		}
		m.byID[a.ID] = a
		m.byKey[a.Key] = a
	}
	return m
}

func (m *Manager) FindByID(id string) (*Application, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.byID[id]; ok {
		return a, nil
	}
	return nil, ErrUnknownApp
}

func (m *Manager) FindByKey(key string) (*Application, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if a, ok := m.byKey[key]; ok {
		return a, nil
	}
	return nil, ErrUnknownApp
}

func (m *Manager) All() []*Application {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Application, 0, len(m.byID))
	for _, a := range m.byID {
		out = append(out, a)
	}
	return out
}

func (m *Manager) Create(a *Application) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.byID[a.ID]; dup {
		return ErrDuplicate
	}
	if _, dup := m.byKey[a.Key]; dup {
		return ErrDuplicate
	}
	if a.Source == "" {
		a.Source = "config"
	}
	m.byID[a.ID] = a
	m.byKey[a.Key] = a
	return nil
}

func (m *Manager) Update(a *Application) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.byID[a.ID]
	if !ok {
		return ErrUnknownApp
	}
	if existing.IsConfigBacked() {
		return ErrReadOnly
	}
	delete(m.byKey, existing.Key)
	m.byID[a.ID] = a
	m.byKey[a.Key] = a
	return nil
}

func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.byID[id]
	if !ok {
		return ErrUnknownApp
	}
	if existing.IsConfigBacked() {
		return ErrReadOnly
	}
	delete(m.byID, id)
	delete(m.byKey, existing.Key)
	return nil
}
