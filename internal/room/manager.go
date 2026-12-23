package room

import (
	"database/sql"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

// ManagerConfig configures runtime Hub creation and lifecycle hooks for Manager.
type ManagerConfig struct {
	TrustNames          bool
	DirectiveFlushDelay time.Duration
	BrainOfflineAfter   time.Duration
	GradingTimeout      time.Duration
	TickInterval        time.Duration
	MaxPlayers          int           // per-room member cap (0 = default 100, <0 unlimited)
	ClarifyTimeout      time.Duration // passed through to room.Config (0 = default)
	DisconnectGrace     time.Duration // passed through to room.Config (0 = default, <0 disables)
	LongQuestionGrace   time.Duration // passed through to room.Config (0 = default, <0 disables)
	BroadcastInterval   time.Duration
	OnHubOpen           func(*Hub)
	OnHubClose          func(string)
}

// Manager coordinates lazy-loaded and active room Hubs backed by SQLite.
type Manager struct {
	mu   sync.RWMutex
	db   *db.DB
	cfg  ManagerConfig
	hubs map[string]*Hub
}

// NewManager creates a room Manager backed by database with the given ManagerConfig.
func NewManager(database *db.DB, cfg ManagerConfig) *Manager {
	if database == nil {
		panic("room.NewManager: database must not be nil")
	}
	return &Manager{
		db:   database,
		cfg:  cfg,
		hubs: make(map[string]*Hub),
	}
}

func (m *Manager) hubConfig(roomID string) Config {
	return Config{
		RoomID:              roomID,
		TrustNames:          m.cfg.TrustNames,
		DirectiveFlushDelay: m.cfg.DirectiveFlushDelay,
		BrainOfflineAfter:   m.cfg.BrainOfflineAfter,
		GradingTimeout:      m.cfg.GradingTimeout,
		TickInterval:        m.cfg.TickInterval,
		MaxPlayers:          m.cfg.MaxPlayers,
		ClarifyTimeout:      m.cfg.ClarifyTimeout,
		DisconnectGrace:     m.cfg.DisconnectGrace,
		LongQuestionGrace:   m.cfg.LongQuestionGrace,
		BroadcastInterval:   m.cfg.BroadcastInterval,
	}
}

// RegisterExistingHub attaches a pre-built Hub under roomID.
func (m *Manager) RegisterExistingHub(roomID string, hub *Hub) {
	if roomID == "" || hub == nil {
		return
	}
	m.mu.Lock()
	m.hubs[roomID] = hub
	m.mu.Unlock()
}

// GetOrLoad returns a cached Hub for roomID or loads it from SQLite using double-checked locking.
// Returns ErrNotFound if roomID does not exist in SQLite.
func (m *Manager) GetOrLoad(roomID string) (*Hub, error) {
	m.mu.RLock()
	if h, ok := m.hubs[roomID]; ok {
		m.mu.RUnlock()
		return h, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	if h, ok := m.hubs[roomID]; ok {
		m.mu.Unlock()
		return h, nil
	}
	h, err := NewHub(m.db, m.hubConfig(roomID))
	if err != nil {
		m.mu.Unlock()
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	m.hubs[roomID] = h
	onOpen := m.cfg.OnHubOpen
	m.mu.Unlock()

	if onOpen != nil {
		onOpen(h)
	}
	return h, nil
}

// CreateRoom persists a new room in SQLite and opens its live Hub.
func (m *Manager) CreateRoom(r *db.Room) (*Hub, error) {
	created, err := m.db.CreateRoom(r)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if h, ok := m.hubs[created.ID]; ok {
		m.mu.Unlock()
		return h, nil
	}
	h, err := NewHub(m.db, m.hubConfig(created.ID))
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	m.hubs[created.ID] = h
	onOpen := m.cfg.OnHubOpen
	m.mu.Unlock()

	if onOpen != nil {
		onOpen(h)
	}
	return h, nil
}

// UpdateRoomSettings persists partial room settings updates in SQLite and applies them
// live to the Hub in memory if currently loaded.
func (m *Manager) UpdateRoomSettings(
	roomID string,
	title *string,
	brainMode *string,
	targetPolicy *string,
	allowGuests *bool,
	allowGuestUploads *bool,
	ownerOnlyDownloads *bool,
	agentTokenHash *string,
	llmConfigJSON *string,
) (*db.Room, error) {
	updated, err := m.db.UpdateRoomSettings(
		roomID,
		title,
		brainMode,
		targetPolicy,
		allowGuests,
		allowGuestUploads,
		ownerOnlyDownloads,
		agentTokenHash,
		llmConfigJSON,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	m.mu.RLock()
	h := m.hubs[roomID]
	m.mu.RUnlock()

	if h != nil {
		h.ApplyRoomSettings(updated)
	}
	return updated, nil
}

// UpdateQuestionSettings persists partial question-setting updates (allowed types, difficulty,
// per-question timer, interview practice) and applies them live to the Hub. Callers validate the values.
func (m *Manager) UpdateQuestionSettings(roomID string, types *[]string, difficulty *string, timerSec *int, interview *bool) (*db.Room, error) {
	updated, err := m.db.UpdateRoomQuestionSettings(roomID, types, difficulty, timerSec, interview)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	m.mu.RLock()
	h := m.hubs[roomID]
	m.mu.RUnlock()
	if h != nil {
		h.ApplyRoomSettings(updated)
	}
	return updated, nil
}

// StartRoom ends the room's setup phase (idempotent). The room's Hub is loaded if needed.
func (m *Manager) StartRoom(roomID string) error {
	h, err := m.GetOrLoad(roomID)
	if err != nil {
		return err
	}
	return h.Start()
}

// loadedHubs returns the hubs currently in memory. Rooms not loaded read fresh rows from SQLite
// when they open, so callers commit their DB change first and then update these.
func (m *Manager) loadedHubs() []*Hub {
	m.mu.RLock()
	defer m.mu.RUnlock()
	hubs := make([]*Hub, 0, len(m.hubs))
	for _, h := range m.hubs {
		hubs = append(hubs, h)
	}
	return hubs
}

// RenamePlayer shows userID's new display name in every loaded room they belong to.
func (m *Manager) RenamePlayer(userID, displayName string) {
	for _, h := range m.loadedHubs() {
		h.renamePlayer(userID, displayName)
	}
}

// PromoteGuest updates every loaded room after db.UpgradeGuest, so the new account's
// permissions apply without a reload.
func (m *Manager) PromoteGuest(userID, displayName string) {
	for _, h := range m.loadedHubs() {
		h.promoteGuest(userID, displayName)
	}
}

// MergeGuest updates every loaded room after db.MergeGuest, so the guest doesn't linger in it.
func (m *Manager) MergeGuest(guestID string, account *db.User) {
	for _, h := range m.loadedHubs() {
		h.mergeGuest(guestID, account)
	}
}

// DeleteRoom closes and removes any active Hub for roomID, fires OnHubClose, and deletes the room from SQLite.
func (m *Manager) DeleteRoom(roomID string) error {
	m.mu.Lock()
	h, loaded := m.hubs[roomID]
	if loaded {
		delete(m.hubs, roomID)
	}
	onClose := m.cfg.OnHubClose
	m.mu.Unlock()

	if loaded {
		if onClose != nil {
			onClose(roomID)
		}
		if h != nil {
			h.Close()
		}
	}

	if err := m.db.DeleteRoom(roomID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

// ListRoomIDs returns a sorted slice of currently loaded room IDs.
func (m *Manager) ListRoomIDs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	ids := make([]string, 0, len(m.hubs))
	for id := range m.hubs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// CloseAll closes every active Hub managed by this Manager and fires OnHubClose hooks.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	type entry struct {
		id  string
		hub *Hub
	}
	items := make([]entry, 0, len(m.hubs))
	for id, h := range m.hubs {
		items = append(items, entry{id: id, hub: h})
	}
	m.hubs = make(map[string]*Hub)
	onClose := m.cfg.OnHubClose
	m.mu.Unlock()

	for _, it := range items {
		if onClose != nil {
			onClose(it.id)
		}
		if it.hub != nil {
			it.hub.Close()
		}
	}
}
