package script

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"bookroom/internal/legado/domain"
)

const (
	maxInfoMapKeys       = 256
	maxInfoMapKeyBytes   = 256
	maxInfoMapValBytes   = 16 << 10  // 16 KiB
	maxInfoMapTotalBytes = 256 << 10 // 256 KiB
	maxInfoMapStoreMaps  = 128       // 128 x 256KiB = 32MiB retained ceiling (F-42; was 1024 = 256MiB)
)

var ErrInfoMapLimit = errors.New("infoMap size or key limit exceeded")

type persistedInfoMap struct {
	Values    map[string]string `json:"values"`
	ExpiresAt int64             `json:"expiresAt,omitempty"`
}

// InfoMap stores persistent per-source explore UI state compatible with Legado MD3 InfoMap.
type InfoMap struct {
	sourceURL string
	store     *InfoMapStore

	saveMu      sync.Mutex
	mu          sync.RWMutex
	data        map[string]string
	totalBytes  int
	version     uint64
	needSave    bool
	saveTimeSec int
	expiresAt   int64
	loaded      bool
}

// InfoMapStore manages per-source InfoMap instances backed by VariableRepository.
type InfoMapStore struct {
	repo    domain.VariableRepository
	mu      sync.Mutex
	maxMaps int
	order   *list.List
	maps    map[string]*list.Element
}

type infoMapStoreEntry struct {
	sourceURL string
	im        *InfoMap
}

// NewInfoMapStore builds an InfoMapStore backed by repo (or in-memory if nil).
func NewInfoMapStore(repo domain.VariableRepository) *InfoMapStore {
	if repo == nil {
		repo = newMemoryVariableRepository()
	}
	return &InfoMapStore{
		repo:    repo,
		maxMaps: maxInfoMapStoreMaps,
		order:   list.New(),
		maps:    make(map[string]*list.Element),
	}
}

func (s *InfoMapStore) getOrCreate(ctx context.Context, sourceURL string) *InfoMap {
	if s == nil {
		return NewInfoMapStore(nil).Get(ctx, sourceURL)
	}
	s.mu.Lock()
	var im *InfoMap
	if elem, ok := s.maps[sourceURL]; ok {
		s.order.MoveToBack(elem)
		im = elem.Value.(*infoMapStoreEntry).im
	} else {
		im = &InfoMap{
			sourceURL: sourceURL,
			store:     s,
			data:      make(map[string]string),
		}
		s.maps[sourceURL] = s.order.PushBack(&infoMapStoreEntry{sourceURL: sourceURL, im: im})
		for s.maxMaps > 0 && s.order.Len() > s.maxMaps {
			evicted := false
			for elem := s.order.Front(); elem != nil; elem = elem.Next() {
				ent := elem.Value.(*infoMapStoreEntry)
				if !ent.im.NeedSave() {
					s.order.Remove(elem)
					delete(s.maps, ent.sourceURL)
					evicted = true
					break
				}
			}
			if !evicted {
				oldest := s.order.Front()
				if oldest == nil {
					break
				}
				ent := oldest.Value.(*infoMapStoreEntry)
				s.order.Remove(oldest)
				delete(s.maps, ent.sourceURL)
			}
		}
	}
	s.mu.Unlock()
	return im
}

// Get returns the InfoMap for sourceURL, hydrating persisted values on first access.
func (s *InfoMapStore) Get(ctx context.Context, sourceURL string) *InfoMap {
	if s == nil {
		return NewInfoMapStore(nil).Get(ctx, sourceURL)
	}
	im := s.getOrCreate(ctx, sourceURL)
	im.ensureLoaded(ctx)
	return im
}

// GetFor returns the cached InfoMap for sourceURL and hydrates it from repo on
// first access. Engine-level callers pass their per-request VariableRepository.
func (s *InfoMapStore) GetFor(ctx context.Context, sourceURL string, repo domain.VariableRepository) *InfoMap {
	if s == nil {
		return NewInfoMapStore(repo).Get(ctx, sourceURL)
	}
	im := s.getOrCreate(ctx, sourceURL)
	im.ensureLoadedFrom(ctx, repo)
	return im
}

func (m *InfoMap) ensureLoaded(ctx context.Context) {
	m.ensureLoadedFrom(ctx, nil)
}

func (m *InfoMap) ensureLoadedFrom(ctx context.Context, repo domain.VariableRepository) {
	if repo == nil && m.store != nil {
		repo = m.store.repo
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().Unix()
	if m.loaded {
		if m.expiresAt > 0 && now >= m.expiresAt {
			m.data = make(map[string]string)
			m.totalBytes = 0
			m.version++
			m.expiresAt = 0
			m.needSave = false
			m.saveTimeSec = 0
			if repo != nil && m.sourceURL != "" {
				_ = repo.DeleteVariable(ctxOrBackground(ctx), m.sourceURL, domain.VariableNameExploreInfoMap)
			}
		}
		return
	}
	if repo == nil || m.sourceURL == "" {
		m.loaded = true
		return
	}
	raw, ok, err := repo.GetVariable(ctxOrBackground(ctx), m.sourceURL, domain.VariableNameExploreInfoMap)
	if err != nil {
		// Do not pin m.loaded = true on transient repository read error.
		return
	}
	m.loaded = true
	if !ok || raw == "" {
		return
	}
	values, expiresAt, expired := decodePersistedInfoMap(raw, now)
	if expired {
		_ = repo.DeleteVariable(ctxOrBackground(ctx), m.sourceURL, domain.VariableNameExploreInfoMap)
		return
	}
	if values != nil {
		bounded, total := boundInfoMapValues(values)
		m.data = bounded
		m.totalBytes = total
		m.expiresAt = expiresAt
	}
}

func boundInfoMapValues(values map[string]string) (map[string]string, int) {
	out := make(map[string]string, min(len(values), maxInfoMapKeys))
	total := 0
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := values[k]
		if len(out) >= maxInfoMapKeys || len(k) > maxInfoMapKeyBytes || len(v) > maxInfoMapValBytes {
			continue
		}
		entryBytes := len(k) + len(v)
		if total+entryBytes > maxInfoMapTotalBytes {
			continue
		}
		out[k] = v
		total += entryBytes
	}
	return out, total
}

func decodePersistedInfoMap(raw string, nowUnix int64) (map[string]string, int64, bool) {
	var envelope persistedInfoMap
	if err := json.Unmarshal([]byte(raw), &envelope); err == nil && (envelope.Values != nil || envelope.ExpiresAt > 0) {
		if envelope.ExpiresAt > 0 && nowUnix >= envelope.ExpiresAt {
			return nil, 0, true
		}
		if envelope.Values == nil {
			envelope.Values = make(map[string]string)
		}
		return envelope.Values, envelope.ExpiresAt, false
	}
	var flat map[string]string
	if err := json.Unmarshal([]byte(raw), &flat); err == nil && flat != nil {
		return flat, 0, false
	}
	return nil, 0, false
}

// SourceURL returns the owning source key.
func (m *InfoMap) SourceURL() string {
	return m.sourceURL
}

// Get returns the value stored for key (empty string if absent).
func (m *InfoMap) Get(key string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.data[key]
}

// Lookup returns the value stored for key and whether it exists.
func (m *InfoMap) Lookup(key string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[key]
	return v, ok
}

// Put stores value under key and returns the previous value (ignoring writes that exceed InfoMap bounds).
func (m *InfoMap) Put(key, value string) string {
	prev, _ := m.TryPut(key, value)
	return prev
}

// TryPut stores value under key enforcing per-key, per-value, count, and total size bounds.
func (m *InfoMap) TryPut(key, value string) (string, error) {
	if len(key) > maxInfoMapKeyBytes {
		return "", fmt.Errorf("%w: key length %d exceeds %d", ErrInfoMapLimit, len(key), maxInfoMapKeyBytes)
	}
	if len(value) > maxInfoMapValBytes {
		return "", fmt.Errorf("%w: value length %d exceeds %d", ErrInfoMapLimit, len(value), maxInfoMapValBytes)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, exists := m.data[key]
	var newTotal int
	if exists {
		newTotal = m.totalBytes - len(prev) + len(value)
	} else {
		if len(m.data) >= maxInfoMapKeys {
			return "", fmt.Errorf("%w: key count exceeds %d", ErrInfoMapLimit, maxInfoMapKeys)
		}
		newTotal = m.totalBytes + len(key) + len(value)
	}
	if newTotal > maxInfoMapTotalBytes {
		return "", fmt.Errorf("%w: total size %d exceeds %d", ErrInfoMapLimit, newTotal, maxInfoMapTotalBytes)
	}
	m.data[key] = value
	m.totalBytes = newTotal
	m.version++
	return prev, nil
}

// SetMap replaces all keys with a copy of values (ignoring writes that exceed InfoMap bounds).
func (m *InfoMap) SetMap(values map[string]string) {
	_ = m.TrySetMap(values)
}

// TrySetMap replaces all keys with a copy of values while enforcing InfoMap bounds.
func (m *InfoMap) TrySetMap(values map[string]string) error {
	if len(values) > maxInfoMapKeys {
		return fmt.Errorf("%w: key count %d exceeds %d", ErrInfoMapLimit, len(values), maxInfoMapKeys)
	}
	next := make(map[string]string, len(values))
	total := 0
	for k, v := range values {
		if len(k) > maxInfoMapKeyBytes {
			return fmt.Errorf("%w: key length %d exceeds %d", ErrInfoMapLimit, len(k), maxInfoMapKeyBytes)
		}
		if len(v) > maxInfoMapValBytes {
			return fmt.Errorf("%w: value length %d exceeds %d", ErrInfoMapLimit, len(v), maxInfoMapValBytes)
		}
		total += len(k) + len(v)
		if total > maxInfoMapTotalBytes {
			return fmt.Errorf("%w: total size %d exceeds %d", ErrInfoMapLimit, total, maxInfoMapTotalBytes)
		}
		next[k] = v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = next
	m.totalBytes = total
	m.version++
	return nil
}

// PutAll merges entries from values into InfoMap (ignoring writes that exceed InfoMap bounds).
func (m *InfoMap) PutAll(values map[string]string) {
	_ = m.TryPutAll(values)
}

// TryPutAll merges entries from values into InfoMap atomically while enforcing bounds.
func (m *InfoMap) TryPutAll(values map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	total := m.totalBytes
	count := len(m.data)
	staged := make(map[string]string, len(values))
	for k, v := range values {
		if len(k) > maxInfoMapKeyBytes {
			return fmt.Errorf("%w: key length %d exceeds %d", ErrInfoMapLimit, len(k), maxInfoMapKeyBytes)
		}
		if len(v) > maxInfoMapValBytes {
			return fmt.Errorf("%w: value length %d exceeds %d", ErrInfoMapLimit, len(v), maxInfoMapValBytes)
		}
		if oldV, hasStaged := staged[k]; hasStaged {
			total = total - len(oldV) + len(v)
		} else if oldV, exists := m.data[k]; exists {
			total = total - len(oldV) + len(v)
		} else {
			count++
			if count > maxInfoMapKeys {
				return fmt.Errorf("%w: key count exceeds %d", ErrInfoMapLimit, maxInfoMapKeys)
			}
			total += len(k) + len(v)
		}
		if total > maxInfoMapTotalBytes {
			return fmt.Errorf("%w: total size %d exceeds %d", ErrInfoMapLimit, total, maxInfoMapTotalBytes)
		}
		staged[k] = v
	}
	for k, v := range staged {
		m.data[k] = v
	}
	m.totalBytes = total
	if len(staged) > 0 {
		m.version++
	}
	return nil
}

// Remove deletes key and returns its previous value.
func (m *InfoMap) Remove(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.data[key]
	if ok {
		delete(m.data, key)
		m.totalBytes = max(0, m.totalBytes-len(key)-len(prev))
		m.version++
	}
	return prev, ok
}

// Clear removes all entries.
func (m *InfoMap) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data) > 0 {
		m.version++
	}
	m.data = make(map[string]string)
	m.totalBytes = 0
}

// ContainsKey reports whether key exists.
func (m *InfoMap) ContainsKey(key string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.data[key]
	return ok
}

// ContainsValue reports whether value exists.
func (m *InfoMap) ContainsValue(value string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, v := range m.data {
		if v == value {
			return true
		}
	}
	return false
}

// IsEmpty reports whether the map has no entries.
func (m *InfoMap) IsEmpty() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.data) == 0
}

// Size returns the number of stored entries.
func (m *InfoMap) Size() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.data)
}

// Keys returns all keys in sorted order.
func (m *InfoMap) Keys() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	keys := make([]string, 0, len(m.data))
	for k := range m.data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Values returns all values ordered by sorted key.
func (m *InfoMap) Values() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	keys := make([]string, 0, len(m.data))
	for k := range m.data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := make([]string, 0, len(keys))
	for _, k := range keys {
		vals = append(vals, m.data[k])
	}
	return vals
}

// Snapshot returns a copy of all entries.
func (m *InfoMap) Snapshot() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string, len(m.data))
	for k, v := range m.data {
		out[k] = v
	}
	return out
}

// Save marks the InfoMap save preference compatible with Legado infoMap.save(time, need).
func (m *InfoMap) Save(timeSec int, need bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveTimeSec = timeSec
	m.needSave = need
}

// NeedSave reports whether deferred saving was requested via Save.
func (m *InfoMap) NeedSave() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.needSave
}

// SaveNow persists the current entries immediately to the backing repository.
func (m *InfoMap) SaveNow(ctx context.Context) error {
	return m.SaveNowTo(ctx, nil)
}

// SaveNowTo persists the current entries immediately to repo (or the store's
// repository when repo is nil).
func (m *InfoMap) SaveNowTo(ctx context.Context, repo domain.VariableRepository) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	m.mu.Lock()
	ver := m.version
	snapshot := make(map[string]string, len(m.data))
	for k, v := range m.data {
		snapshot[k] = v
	}
	var expiresAt int64
	if m.saveTimeSec > 0 {
		expiresAt = time.Now().Unix() + int64(m.saveTimeSec)
	}
	if repo == nil && m.store != nil {
		repo = m.store.repo
	}
	sourceURL := m.sourceURL
	m.mu.Unlock()

	if repo != nil && sourceURL != "" {
		raw, err := json.Marshal(persistedInfoMap{
			Values:    snapshot,
			ExpiresAt: expiresAt,
		})
		if err != nil {
			return err
		}
		if err := repo.PutVariable(ctxOrBackground(ctx), sourceURL, domain.VariableNameExploreInfoMap, string(raw)); err != nil {
			return err
		}
	}

	m.mu.Lock()
	m.expiresAt = expiresAt
	m.saveTimeSec = 0
	if m.version == ver {
		m.needSave = false
	}
	m.mu.Unlock()
	return nil
}

// SaveIfNeeded persists entries only if Save(..., true) was requested without a subsequent SaveNow.
func (m *InfoMap) SaveIfNeeded(ctx context.Context) error {
	return m.SaveIfNeededTo(ctx, nil)
}

// SaveIfNeededTo persists deferred InfoMap state to repo when Save(..., true) was requested.
func (m *InfoMap) SaveIfNeededTo(ctx context.Context, repo domain.VariableRepository) error {
	if !m.NeedSave() {
		return nil
	}
	return m.SaveNowTo(ctx, repo)
}

func ctxOrBackground(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}
