package scrape

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/config"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// RegisteredProvider pairs a static plugin Descriptor with its Factory.
type RegisteredProvider struct {
	Descriptor Descriptor
	Factory    Factory
}

var (
	registryMu  sync.RWMutex
	registryMap = map[string]RegisteredProvider{}
)

// Register registers a metadata provider plugin. Duplicate IDs panic so package init collisions fail loudly.
func Register(desc Descriptor, factory Factory) {
	if desc.ID == "" {
		panic("scrape: Register called with empty Descriptor.ID")
	}
	if factory == nil {
		panic(fmt.Sprintf("scrape: Register(%q) called with nil Factory", desc.ID))
	}
	desc = normalizeDescriptor(desc)

	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registryMap[desc.ID]; exists {
		panic(fmt.Sprintf("scrape: duplicate provider %q", desc.ID))
	}
	registryMap[desc.ID] = RegisteredProvider{
		Descriptor: desc,
		Factory:    factory,
	}
}

func normalizeDescriptor(desc Descriptor) Descriptor {
	if desc.Name == "" {
		desc.Name = desc.ID
	}
	if len(desc.WorkTypes) == 0 && desc.WorkType != "" {
		desc.WorkTypes = []model.WorkType{desc.WorkType}
	}
	if desc.WorkType == "" && len(desc.WorkTypes) > 0 {
		desc.WorkType = desc.WorkTypes[0]
	}
	if desc.WorkType == "" {
		desc.WorkType = model.WorkTypePublished
		desc.WorkTypes = []model.WorkType{model.WorkTypePublished}
	}
	if desc.DefaultPriority <= 0 {
		desc.DefaultPriority = 100
	}
	if desc.DefaultRateLimit <= 0 {
		desc.DefaultRateLimit = 1
	}
	if desc.RiskLevel == "" {
		desc.RiskLevel = RiskCommunity
	}
	// Clone slices so callers cannot mutate registry state.
	desc.WorkTypes = slices.Clone(desc.WorkTypes)
	desc.Languages = slices.Clone(desc.Languages)
	desc.AuthEnvVars = slices.Clone(desc.AuthEnvVars)
	desc.SettingsSchema = slices.Clone(desc.SettingsSchema)
	return desc
}

// Registered returns a snapshot of all registered providers sorted by DefaultPriority ASC, ID ASC.
func Registered() []RegisteredProvider {
	registryMu.RLock()
	out := make([]RegisteredProvider, 0, len(registryMap))
	for _, rp := range registryMap {
		out = append(out, rp)
	}
	registryMu.RUnlock()

	slices.SortFunc(out, func(a, b RegisteredProvider) int {
		if c := cmp.Compare(a.Descriptor.DefaultPriority, b.Descriptor.DefaultPriority); c != 0 {
			return c
		}
		return cmp.Compare(a.Descriptor.ID, b.Descriptor.ID)
	})
	return out
}

// LookupRegistered returns a registered provider by ID.
func LookupRegistered(id string) (RegisteredProvider, bool) {
	registryMu.RLock()
	rp, ok := registryMap[id]
	registryMu.RUnlock()
	return rp, ok
}

// EnvLookupFunc builds an environment lookup function that honors legacy fields on cfg first
// and falls back to os.Getenv("BOOKROOM_...") for generalized provider configuration.
func EnvLookupFunc(cfg *config.Config) func(string) string {
	return func(name string) string {
		key := name
		if !strings.HasPrefix(key, "BOOKROOM_") {
			key = "BOOKROOM_" + key
		}
		if cfg != nil {
			switch key {
			case "BOOKROOM_GOOGLE_BOOKS_KEY":
				if cfg.GoogleBooksKey != "" {
					return cfg.GoogleBooksKey
				}
			case "BOOKROOM_HARDCOVER_TOKEN":
				if cfg.HardcoverToken != "" {
					return cfg.HardcoverToken
				}
			case "BOOKROOM_OPENLIBRARY_ENABLED":
				return strconv.FormatBool(cfg.OpenLibraryEnable)
			case "BOOKROOM_OPENLIBRARY_CONTACT":
				if cfg.OpenLibraryUA != "" {
					return cfg.OpenLibraryUA
				}
			case "BOOKROOM_DOUBAN_ENABLED":
				if cfg.DoubanEnable {
					return "true"
				}
			case "BOOKROOM_XIAOSHUOHUB_ENABLED":
				return strconv.FormatBool(cfg.XSHEnable)
			case "BOOKROOM_XIAOSHUOHUB_URL":
				if cfg.XSHBaseURL != "" {
					return cfg.XSHBaseURL
				}
			case "BOOKROOM_XIAOSHUOHUB_APP_KEY":
				if cfg.XSHAppKey != "" {
					return cfg.XSHAppKey
				}
			case "BOOKROOM_XIAOSHUOHUB_APP_SECRET":
				if cfg.XSHAppSecret != "" {
					return cfg.XSHAppSecret
				}
			}
		}
		if v := os.Getenv(key); v != "" {
			return v
		}
		if key != name {
			return os.Getenv(name)
		}
		return ""
	}
}

// BuildFromRegistry constructs a Service from all providers registered via Register(),
// loading persisted runtime overrides from st and credentials/defaults from cfg + environment.
func BuildFromRegistry(st *store.Store, lib *library.Service, interval time.Duration, log *slog.Logger, cfg *config.Config) (*Service, error) {
	if log == nil {
		log = slog.Default()
	}
	envFn := EnvLookupFunc(cfg)
	states := map[string]db.ProviderState{}
	if st != nil {
		rows, err := st.Q.ListProviderStates(context.Background())
		if err != nil {
			return nil, fmt.Errorf("scrape: list provider states: %w", err)
		}
		for _, r := range rows {
			states[r.Provider] = r
		}
	}

	reg := Registered()
	entries := make([]*providerEntry, 0, len(reg))
	for _, rp := range reg {
		stRow, hasRow := states[rp.Descriptor.ID]
		entry := &providerEntry{
			desc:    rp.Descriptor,
			factory: rp.Factory,
			envFn:   envFn,
		}
		if hasRow {
			applyDBRowToEntry(entry, stRow)
		}
		if err := entry.rebuild(); err != nil {
			return nil, fmt.Errorf("scrape: init provider %q: %w", rp.Descriptor.ID, err)
		}
		entries = append(entries, entry)
	}

	s := &Service{
		st:       st,
		lib:      lib,
		entries:  entries,
		envFn:    envFn,
		interval: interval,
		http:     newCoverClient(),
		wake:     make(chan struct{}, 1),
		log:      log,
	}
	s.sortEntriesLocked()
	return s, nil
}

func applyDBRowToEntry(entry *providerEntry, row db.ProviderState) {
	if row.Enabled != nil {
		b := *row.Enabled != 0
		entry.enabledOverride = &b
	}
	if row.Priority != nil {
		p := int(*row.Priority)
		entry.priorityOverride = &p
	}
	if row.RateLimit != nil && *row.RateLimit > 0 {
		rl := *row.RateLimit
		entry.rateLimitOverride = &rl
	}
	entry.lastError = row.LastError
	if row.SettingsJson != "" && row.SettingsJson != "{}" {
		var m map[string]string
		if err := json.Unmarshal([]byte(row.SettingsJson), &m); err == nil && m != nil {
			entry.settings = filterSecretSettings(entry.desc, m)
		}
	}
}

func filterSecretSettings(desc Descriptor, in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	secretKeys := map[string]bool{}
	allowedKeys := map[string]bool{}
	for _, f := range desc.SettingsSchema {
		allowedKeys[f.Key] = true
		if f.Secret {
			secretKeys[f.Key] = true
		}
	}
	out := map[string]string{}
	for k, v := range in {
		if secretKeys[k] || looksLikeSecretKey(k) {
			continue
		}
		if len(allowedKeys) > 0 && !allowedKeys[k] {
			continue
		}
		if v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func looksLikeSecretKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	for _, needle := range []string{"secret", "token", "password", "apikey", "api_key"} {
		if strings.Contains(lk, needle) {
			return true
		}
	}
	return lk == "key"
}
