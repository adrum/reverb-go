package apps

import "sync"

// Merged composes two Stores. Reads check the static store first, then the
// mutable store. Writes go only to the mutable store; attempts to mutate a
// static-backed app return ErrReadOnly.
//
// The runtime treats this as a single Store. The admin UI uses the Source
// field on each Application to render config-backed entries as read-only.
type Merged struct {
	static  Store // immutable (config / env / Laravel)
	mutable Store // mutable (SQLite)

	// keyCache lets FindByKey resolve in O(1) without scanning both stores.
	// Refreshed lazily on miss; small enough that staleness is harmless.
	mu      sync.RWMutex
	byKey   map[string]*Application
}

func NewMerged(static, mutable Store) *Merged {
	return &Merged{static: static, mutable: mutable, byKey: make(map[string]*Application)}
}

func (m *Merged) FindByID(id string) (*Application, error) {
	if a, err := m.static.FindByID(id); err == nil {
		return a, nil
	}
	return m.mutable.FindByID(id)
}

func (m *Merged) FindByKey(key string) (*Application, error) {
	m.mu.RLock()
	if a, ok := m.byKey[key]; ok {
		m.mu.RUnlock()
		return a, nil
	}
	m.mu.RUnlock()

	if a, err := m.static.FindByKey(key); err == nil {
		m.cache(a)
		return a, nil
	}
	a, err := m.mutable.FindByKey(key)
	if err == nil {
		m.cache(a)
	}
	return a, err
}

func (m *Merged) cache(a *Application) {
	m.mu.Lock()
	m.byKey[a.Key] = a
	m.mu.Unlock()
}

func (m *Merged) invalidateCache() {
	m.mu.Lock()
	m.byKey = make(map[string]*Application)
	m.mu.Unlock()
}

func (m *Merged) All() []*Application {
	a := m.static.All()
	b := m.mutable.All()
	out := make([]*Application, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

func (m *Merged) Create(a *Application) error {
	// Refuse if an entry exists in either store.
	if _, err := m.static.FindByID(a.ID); err == nil {
		return ErrDuplicate
	}
	if _, err := m.static.FindByKey(a.Key); err == nil {
		return ErrDuplicate
	}
	if a.Source == "" {
		a.Source = "db"
	}
	err := m.mutable.Create(a)
	if err == nil {
		m.invalidateCache()
	}
	return err
}

func (m *Merged) Update(a *Application) error {
	if _, err := m.static.FindByID(a.ID); err == nil {
		return ErrReadOnly
	}
	err := m.mutable.Update(a)
	if err == nil {
		m.invalidateCache()
	}
	return err
}

func (m *Merged) Delete(id string) error {
	if _, err := m.static.FindByID(id); err == nil {
		return ErrReadOnly
	}
	err := m.mutable.Delete(id)
	if err == nil {
		m.invalidateCache()
	}
	return err
}
