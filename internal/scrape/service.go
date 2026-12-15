package scrape

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

const (
	searchConcurrency        = 8
	perProviderSearch        = 8 * time.Second
	searchTotalTimeout       = 15 * time.Second
	searchWaitSlack          = 250 * time.Millisecond
	perProviderAutoFill      = 12 * time.Second
	autoFillTotalBudget      = 60 * time.Second
	autoFillMaxProviders     = 12
	perProviderTest          = 15 * time.Second
	maxAttempts              = 5
	maxCandidatesPerProvider = 20
	maxTotalCandidates       = 200
	maxLastErrorLen          = 240
	enqueueFailedCooldown    = 5 * time.Minute
	enqueueRetryCooldown     = 1 * time.Minute
)

type providerEntry struct {
	desc              Descriptor
	factory           Factory
	envFn             func(string) string
	provider          Provider
	enabledOverride   *bool
	priorityOverride  *int
	rateLimitOverride *float64
	settings          map[string]string
	lastError         string
	fallbackPriority  int
}

func (e *providerEntry) effectivePriority() int {
	if e.priorityOverride != nil {
		return *e.priorityOverride
	}
	if e.desc.DefaultPriority > 0 {
		return e.desc.DefaultPriority
	}
	return e.fallbackPriority
}

func (e *providerEntry) effectiveRateLimit() float64 {
	if e.rateLimitOverride != nil && *e.rateLimitOverride > 0 {
		return *e.rateLimitOverride
	}
	if e.desc.DefaultRateLimit > 0 {
		return e.desc.DefaultRateLimit
	}
	return 1
}

func (e *providerEntry) secrets() []string {
	var out []string
	if e.envFn != nil {
		for _, envName := range e.desc.AuthEnvVars {
			if v := e.envFn(envName); v != "" {
				out = append(out, v)
			}
		}
		for _, f := range e.desc.SettingsSchema {
			if f.Secret && f.EnvVar != "" {
				if v := e.envFn(f.EnvVar); v != "" && !slices.Contains(out, v) {
					out = append(out, v)
				}
			}
		}
	}
	return out
}

func (e *providerEntry) isConfigured() bool {
	if !e.desc.RequiresAuth {
		return true
	}
	if len(e.desc.AuthEnvVars) == 0 {
		if e.provider != nil {
			ok, _ := e.provider.Enabled()
			return ok
		}
		return false
	}
	for _, envName := range e.desc.AuthEnvVars {
		if e.envFn == nil || e.envFn(envName) == "" {
			return false
		}
	}
	return true
}

func (e *providerEntry) effectiveEnabled() (bool, string) {
	if e.enabledOverride != nil {
		if !*e.enabledOverride {
			return false, "disabled by administrator"
		}
		if e.desc.RequiresAuth && !e.isConfigured() {
			return false, missingCredentialsReason(e.desc)
		}
		if e.provider != nil {
			return e.provider.Enabled()
		}
		return true, ""
	}
	if e.provider != nil {
		return e.provider.Enabled()
	}
	return e.desc.DefaultEnabled, ""
}

func (e *providerEntry) supportsWorkType(wt model.WorkType) bool {
	if wt == "" || wt == model.WorkTypeUnknown {
		return true
	}
	if len(e.desc.WorkTypes) > 0 {
		return slices.Contains(e.desc.WorkTypes, wt)
	}
	if e.provider != nil {
		return e.provider.WorkType() == wt
	}
	return e.desc.WorkType == wt
}

func (e *providerEntry) isWebnovelOnly() bool {
	if len(e.desc.WorkTypes) > 0 {
		return len(e.desc.WorkTypes) == 1 && e.desc.WorkTypes[0] == model.WorkTypeWebnovel
	}
	if e.provider != nil {
		return e.provider.WorkType() == model.WorkTypeWebnovel
	}
	return e.desc.WorkType == model.WorkTypeWebnovel
}

func (e *providerEntry) buildRuntimeConfig(enabled *bool, rateLimit *float64, settings map[string]string) RuntimeConfig {
	rc := RuntimeConfig{
		Env:      e.envFn,
		Enabled:  enabled,
		Settings: maps.Clone(settings),
	}
	if rateLimit != nil {
		rc.RateLimit = *rateLimit
	}
	return rc
}

func (e *providerEntry) rebuild() error {
	rc := e.buildRuntimeConfig(e.enabledOverride, e.rateLimitOverride, e.settings)
	if e.factory != nil {
		p, err := e.factory(rc)
		if err != nil {
			return err
		}
		e.provider = p
		return nil
	}
	if cfg, ok := e.provider.(Configurable); ok {
		return cfg.Configure(rc)
	}
	return nil
}

func missingCredentialsReason(desc Descriptor) string {
	if len(desc.AuthEnvVars) == 0 {
		return "missing required credentials"
	}
	return "set " + strings.Join(desc.AuthEnvVars, ", ")
}

// Service runs searches, applies candidates, manages runtime provider configuration, and drives the background gap filler.
type Service struct {
	st       *store.Store
	lib      *library.Service
	mu       sync.RWMutex
	configMu sync.Mutex // serializes provider config mutations outside s.mu (no SQLite/factory under s.mu)
	entries  []*providerEntry
	envFn    func(string) string
	interval time.Duration
	http     *http.Client
	wake     chan struct{}
	log      *slog.Logger

	// Optional budget overrides used by tests; zero values fall back to package constants.
	searchTotalBudgetOverride    time.Duration
	perProviderSearchOverride    time.Duration
	searchWaitSlackOverride      time.Duration
	autoFillBudgetOverride       time.Duration
	perProviderAutoFillOverride  time.Duration
	autoFillMaxProvidersOverride int
}

func (s *Service) effectiveSearchTotalTimeout() time.Duration {
	if s.searchTotalBudgetOverride > 0 {
		return s.searchTotalBudgetOverride
	}
	return searchTotalTimeout
}

func (s *Service) effectivePerProviderSearch() time.Duration {
	if s.perProviderSearchOverride > 0 {
		return s.perProviderSearchOverride
	}
	return perProviderSearch
}

func (s *Service) effectiveSearchWaitSlack() time.Duration {
	if s.searchWaitSlackOverride > 0 {
		return s.searchWaitSlackOverride
	}
	return searchWaitSlack
}

func (s *Service) effectiveAutoFillBudget() time.Duration {
	if s.autoFillBudgetOverride > 0 {
		return s.autoFillBudgetOverride
	}
	return autoFillTotalBudget
}

func (s *Service) effectivePerProviderAutoFill() time.Duration {
	if s.perProviderAutoFillOverride > 0 {
		return s.perProviderAutoFillOverride
	}
	return perProviderAutoFill
}

func (s *Service) effectiveAutoFillMaxProviders() int {
	if s.autoFillMaxProvidersOverride > 0 {
		return s.autoFillMaxProvidersOverride
	}
	return autoFillMaxProviders
}

// New builds the service from an explicit slice of providers (intended for tests and custom embedding).
func New(st *store.Store, lib *library.Service, interval time.Duration, log *slog.Logger, providers ...Provider) *Service {
	if log == nil {
		log = slog.Default()
	}
	envFn := EnvLookupFunc(nil)
	states := map[string]db.ProviderState{}
	if st != nil {
		if rows, err := st.Q.ListProviderStates(context.Background()); err == nil {
			for _, r := range rows {
				states[r.Provider] = r
			}
		}
	}

	entries := make([]*providerEntry, 0, len(providers))
	for i, p := range providers {
		if p == nil {
			continue
		}
		var desc Descriptor
		if d, ok := p.(Describable); ok {
			desc = normalizeDescriptor(d.Descriptor())
		} else {
			ok, _ := p.Enabled()
			desc = normalizeDescriptor(Descriptor{
				ID:               p.ID(),
				Name:             p.Name(),
				WorkType:         p.WorkType(),
				WorkTypes:        []model.WorkType{p.WorkType()},
				DefaultPriority:  (i + 1) * 10,
				DefaultEnabled:   ok,
				DefaultRateLimit: 1,
				RiskLevel:        RiskCommunity,
			})
		}
		entry := &providerEntry{
			desc:             desc,
			envFn:            envFn,
			provider:         p,
			fallbackPriority: (i + 1) * 10,
		}
		if stRow, ok := states[p.ID()]; ok {
			applyDBRowToEntry(entry, stRow)
			if cfg, ok := p.(Configurable); ok {
				_ = cfg.Configure(RuntimeConfig{
					Env:       envFn,
					Enabled:   entry.enabledOverride,
					RateLimit: entry.effectiveRateLimit(),
					Settings:  maps.Clone(entry.settings),
				})
			}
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
	return s
}

func (s *Service) sortEntriesLocked() {
	slices.SortStableFunc(s.entries, func(a, b *providerEntry) int {
		if c := cmp.Compare(a.effectivePriority(), b.effectivePriority()); c != 0 {
			return c
		}
		return cmp.Compare(a.desc.ID, b.desc.ID)
	})
}

func (s *Service) snapshotEntries() []*providerEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*providerEntry, len(s.entries))
	for i, e := range s.entries {
		cp := *e
		cp.settings = maps.Clone(e.settings)
		out[i] = &cp
	}
	return out
}

func (s *Service) findEntryLocked(id string) (*providerEntry, bool) {
	for _, e := range s.entries {
		if e.desc.ID == id {
			return e, true
		}
	}
	return nil, false
}

func (s *Service) snapshotEntry(id string) (*providerEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.findEntryLocked(id)
	if !ok {
		return nil, false
	}
	cp := *e
	cp.settings = maps.Clone(e.settings)
	return &cp, true
}

// SetCoverHTTPClient overrides the HTTP client used to download candidate covers (intended for tests).
func (s *Service) SetCoverHTTPClient(c *http.Client) {
	if c != nil {
		s.http = c
	}
}

// newCoverClient returns an SSRF-hardened HTTP client for cover image downloads: dial-time IP checks
// block loopback, link-local, and private addresses on every hop, and redirects are validated per hop.
func newCoverClient() *http.Client {
	return newSafeHTTPClient(30 * time.Second)
}

func validCoverURL(u *url.URL) bool {
	return validHTTPURL(u)
}

func (s *Service) pausedUntil(ctx context.Context, id string) time.Time {
	if s.st == nil {
		return time.Time{}
	}
	st, err := s.st.Q.GetProviderState(ctx, id)
	if err != nil || st.PausedUntil <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(st.PausedUntil)
}

func (s *Service) pause(ctx context.Context, q *PauseError, secrets ...string) {
	if s.st == nil || q == nil || ctx.Err() != nil {
		return
	}
	now := time.Now()
	retryAt := clampRetryAt(now, q.RetryAt)
	if retryAt.IsZero() {
		return
	}
	clamped := *q
	clamped.RetryAt = retryAt
	if err := s.st.WQ.SetProviderPausedUntil(ctx, db.SetProviderPausedUntilParams{
		Provider: clamped.Provider, PausedUntil: clamped.RetryAt.UnixMilli(), UpdatedAt: now.UnixMilli(),
	}); err != nil {
		s.log.Warn("scrape: persist pause", "provider", clamped.Provider, "err", err)
	}
	s.recordError(ctx, clamped.Provider, &clamped, secrets...)
}

func (s *Service) recordError(ctx context.Context, id string, err error, secrets ...string) {
	if s.st == nil || err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	msg := normalizeErrorSummary(RedactString(err.Error(), secrets...), maxLastErrorLen)
	if dbErr := s.st.WQ.SetProviderLastError(ctx, db.SetProviderLastErrorParams{
		Provider: id, LastError: msg, UpdatedAt: time.Now().UnixMilli(),
	}); dbErr != nil {
		s.log.Warn("scrape: persist last_error", "provider", id, "err", dbErr)
	}
	s.mu.Lock()
	if e, ok := s.findEntryLocked(id); ok {
		e.lastError = msg
	}
	s.mu.Unlock()
}

func (s *Service) clearError(ctx context.Context, id string) {
	if s.st == nil || ctx.Err() != nil {
		return
	}
	s.mu.RLock()
	e, ok := s.findEntryLocked(id)
	needClear := ok && e.lastError != ""
	s.mu.RUnlock()
	if !needClear {
		return
	}
	if dbErr := s.st.WQ.SetProviderLastError(ctx, db.SetProviderLastErrorParams{
		Provider: id, LastError: "", UpdatedAt: time.Now().UnixMilli(),
	}); dbErr != nil {
		s.log.Warn("scrape: clear last_error", "provider", id, "err", dbErr)
		return
	}
	s.mu.Lock()
	if e, ok := s.findEntryLocked(id); ok && e.lastError != "" {
		e.lastError = ""
	}
	s.mu.Unlock()
}

// Providers lists every source sorted by effective priority ASC, ID ASC with full descriptor and runtime state.
func (s *Service) Providers(ctx context.Context) []model.MetadataProviderInfo {
	states := s.loadStatesMap(ctx)
	entries := s.snapshotEntries()
	out := make([]model.MetadataProviderInfo, 0, len(entries))
	for _, e := range entries {
		row, hasRow := states[e.desc.ID]
		out = append(out, e.toAPI(row, hasRow))
	}
	return out
}

func (s *Service) loadStatesMap(ctx context.Context) map[string]db.ProviderState {
	states := map[string]db.ProviderState{}
	if s.st == nil {
		return states
	}
	rows, err := s.st.Q.ListProviderStates(ctx)
	if err != nil {
		return states
	}
	for _, r := range rows {
		states[r.Provider] = r
	}
	return states
}

func (e *providerEntry) toAPI(row db.ProviderState, hasRow bool) model.MetadataProviderInfo {
	ok, reason := e.effectiveEnabled()
	prio := e.effectivePriority()
	defPrio := e.desc.DefaultPriority
	defEnabled := e.desc.DefaultEnabled
	reqAuth := e.desc.RequiresAuth
	configured := e.isConfigured()
	rl := e.effectiveRateLimit()
	defRL := e.desc.DefaultRateLimit
	risk := model.MetadataProviderRiskLevel(e.desc.RiskLevel)

	wtCopy := slices.Clone(e.desc.WorkTypes)
	if wtCopy == nil {
		wtCopy = []model.WorkType{}
	}
	langCopy := slices.Clone(e.desc.Languages)
	if langCopy == nil {
		langCopy = []string{}
	}
	authCopy := slices.Clone(e.desc.AuthEnvVars)
	if authCopy == nil {
		authCopy = []string{}
	}
	caps := model.ProviderCapabilities{
		Isbn:        e.desc.Capabilities.ISBN,
		TitleAuthor: e.desc.Capabilities.TitleAuthor,
		Cover:       e.desc.Capabilities.Cover,
		Series:      e.desc.Capabilities.Series,
		Webnovel:    e.desc.Capabilities.Webnovel,
	}
	schema := make([]model.ProviderSettingField, 0, len(e.desc.SettingsSchema))
	for _, f := range e.desc.SettingsSchema {
		sf := model.ProviderSettingField{
			Key:    f.Key,
			Label:  f.Label,
			Type:   f.Type,
			Secret: f.Secret,
		}
		if f.Description != "" {
			sf.Description = new(f.Description)
		}
		if f.EnvVar != "" {
			sf.EnvVar = new(f.EnvVar)
		}
		if f.DefaultValue != "" && !f.Secret {
			sf.DefaultValue = new(f.DefaultValue)
		}
		schema = append(schema, sf)
	}
	settingsOut := filterSecretSettings(e.desc, e.settings)
	if settingsOut == nil {
		settingsOut = map[string]string{}
	}

	mp := model.MetadataProviderInfo{
		Id:               e.desc.ID,
		Name:             e.desc.Name,
		WorkType:         e.desc.WorkType,
		Enabled:          ok,
		Description:      opt(e.desc.Description),
		WorkTypes:        &wtCopy,
		Languages:        &langCopy,
		Priority:         &prio,
		DefaultPriority:  &defPrio,
		DefaultEnabled:   &defEnabled,
		EnabledOverride:  e.enabledOverride,
		RequiresAuth:     &reqAuth,
		Configured:       &configured,
		AuthEnvVars:      &authCopy,
		RateLimit:        &rl,
		DefaultRateLimit: &defRL,
		RiskLevel:        &risk,
		Capabilities:     &caps,
		SourceProject:    opt(e.desc.SourceProject),
		DocsUrl:          opt(e.desc.DocsURL),
		SettingsSchema:   &schema,
		Settings:         &settingsOut,
	}
	if reason != "" {
		mp.Reason = &reason
	}
	lastErr := e.lastError
	if hasRow {
		if row.PausedUntil > 0 {
			until := time.UnixMilli(row.PausedUntil)
			if time.Now().Before(until) {
				mp.PausedUntil = &until
			}
		}
		lastErr = row.LastError
	}
	if lastErr != "" {
		mp.LastError = new(RedactString(lastErr, e.secrets()...))
	}
	return mp
}

func isOmitted(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) == 0
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// UpdateProvider validates and persists runtime configuration overrides for provider id,
// rebuilding its active instance without storing secrets in SQLite.
func (s *Service) UpdateProvider(ctx context.Context, id string, req model.UpdateMetadataProviderRequest) (model.MetadataProviderInfo, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()

	s.mu.RLock()
	liveEntry, ok := s.findEntryLocked(id)
	if !ok {
		s.mu.RUnlock()
		return model.MetadataProviderInfo{}, apperr.NotFound("unknown provider " + id)
	}
	snap := *liveEntry
	snap.settings = maps.Clone(liveEntry.settings)
	s.mu.RUnlock()
	entry := &snap

	nextEnabled := entry.enabledOverride
	if !isOmitted(req.Enabled) {
		if isJSONNull(req.Enabled) {
			nextEnabled = nil
		} else {
			var b bool
			if err := json.Unmarshal(req.Enabled, &b); err != nil {
				return model.MetadataProviderInfo{}, apperr.BadRequest("enabled must be a boolean or null")
			}
			nextEnabled = &b
		}
	}

	nextPriority := entry.priorityOverride
	if !isOmitted(req.Priority) {
		if isJSONNull(req.Priority) {
			nextPriority = nil
		} else {
			var p int
			if err := json.Unmarshal(req.Priority, &p); err != nil || p < 1 || p > 10000 {
				return model.MetadataProviderInfo{}, apperr.BadRequest("priority must be an integer between 1 and 10000")
			}
			nextPriority = &p
		}
	}

	nextRate := entry.rateLimitOverride
	if !isOmitted(req.RateLimit) {
		if isJSONNull(req.RateLimit) {
			nextRate = nil
		} else {
			var rl float64
			if err := json.Unmarshal(req.RateLimit, &rl); err != nil || math.IsNaN(rl) || math.IsInf(rl, 0) || rl <= 0 || rl > 50 {
				return model.MetadataProviderInfo{}, apperr.BadRequest("rateLimit must be > 0 and <= 50")
			}
			nextRate = &rl
		}
	}

	nextSettings := maps.Clone(entry.settings)
	if !isOmitted(req.Settings) {
		if isJSONNull(req.Settings) {
			nextSettings = nil
		} else {
			var patch map[string]*string
			if err := json.Unmarshal(req.Settings, &patch); err != nil || patch == nil {
				return model.MetadataProviderInfo{}, apperr.BadRequest("settings must be an object of string or null values")
			}
			schemaByKey := map[string]SettingField{}
			for _, f := range entry.desc.SettingsSchema {
				schemaByKey[f.Key] = f
			}
			if nextSettings == nil {
				nextSettings = map[string]string{}
			}
			for k, val := range patch {
				field, inSchema := schemaByKey[k]
				if (inSchema && field.Secret) || looksLikeSecretKey(k) {
					envHint := ""
					if inSchema && field.EnvVar != "" {
						envHint = field.EnvVar
					} else if len(entry.desc.AuthEnvVars) > 0 {
						envHint = strings.Join(entry.desc.AuthEnvVars, ", ")
					}
					if envHint != "" {
						return model.MetadataProviderInfo{}, apperr.BadRequest(fmt.Sprintf("setting %q is a secret and cannot be stored in SQLite; set %s in the environment", k, envHint))
					}
					return model.MetadataProviderInfo{}, apperr.BadRequest(fmt.Sprintf("setting %q is a secret and cannot be stored in SQLite", k))
				}
				if !inSchema {
					return model.MetadataProviderInfo{}, apperr.BadRequest(fmt.Sprintf("unknown setting %q for provider %s", k, id))
				}
				if val == nil || *val == "" {
					delete(nextSettings, k)
					continue
				}
				if len(*val) > 512 {
					return model.MetadataProviderInfo{}, apperr.BadRequest(fmt.Sprintf("setting %q exceeds maximum length of 512", k))
				}
				if strings.EqualFold(k, "country") && !ValidCountryCode(*val) {
					return model.MetadataProviderInfo{}, apperr.BadRequest("country must be a two-letter lowercase ISO country code")
				}
				if strings.EqualFold(k, "language") && !ValidWikiLanguage(*val) {
					return model.MetadataProviderInfo{}, apperr.BadRequest("language must be a valid lowercase language tag")
				}
				// Legacy/test-only compatibility: built-in providers do not expose baseUrl in
				// SettingsSchema; custom providers/tests may still validate it through here.
				if strings.EqualFold(k, "baseUrl") {
					if err := validateBaseURL(*val); err != nil {
						return model.MetadataProviderInfo{}, apperr.BadRequest(err.Error())
					}
				}
				nextSettings[k] = *val
			}
			if len(nextSettings) == 0 {
				nextSettings = nil
			}
		}
	}

	if nextEnabled != nil && *nextEnabled && entry.desc.RequiresAuth && !entry.isConfigured() {
		return model.MetadataProviderInfo{}, apperr.Conflict(fmt.Sprintf("%s requires credentials (%s) before it can be enabled", id, strings.Join(entry.desc.AuthEnvVars, ", ")))
	}

	var nextProv Provider
	if entry.factory != nil {
		var err error
		nextProv, err = entry.factory(entry.buildRuntimeConfig(nextEnabled, nextRate, nextSettings))
		if err != nil {
			return model.MetadataProviderInfo{}, apperr.BadRequest(err.Error())
		}
	}

	settingsJSON := "{}"
	if len(nextSettings) > 0 {
		b, err := json.Marshal(nextSettings)
		if err != nil {
			return model.MetadataProviderInfo{}, err
		}
		settingsJSON = string(b)
	}

	var dbEnabled *int64
	if nextEnabled != nil {
		var v int64
		if *nextEnabled {
			v = 1
		}
		dbEnabled = &v
	}
	var dbPriority *int64
	if nextPriority != nil {
		v := int64(*nextPriority)
		dbPriority = &v
	}

	// Validate/apply non-factory Configurable providers before persisting, restoring the old config on persist failure.
	var cfg Configurable
	oldRC := entry.buildRuntimeConfig(entry.enabledOverride, entry.rateLimitOverride, entry.settings)
	if nextProv == nil {
		if c, ok := liveEntry.provider.(Configurable); ok {
			if err := c.Configure(entry.buildRuntimeConfig(nextEnabled, nextRate, nextSettings)); err != nil {
				return model.MetadataProviderInfo{}, apperr.BadRequest(err.Error())
			}
			cfg = c
		}
	}

	if s.st != nil {
		if err := s.st.WQ.UpsertProviderConfig(ctx, db.UpsertProviderConfigParams{
			Provider:     id,
			Enabled:      dbEnabled,
			Priority:     dbPriority,
			RateLimit:    nextRate,
			SettingsJson: settingsJSON,
			UpdatedAt:    time.Now().UnixMilli(),
		}); err != nil {
			if cfg != nil {
				_ = cfg.Configure(oldRC)
			}
			return model.MetadataProviderInfo{}, err
		}
	}

	s.mu.Lock()
	if live, ok := s.findEntryLocked(id); ok {
		live.enabledOverride = nextEnabled
		live.priorityOverride = nextPriority
		live.rateLimitOverride = nextRate
		live.settings = nextSettings
		if nextProv != nil {
			live.provider = nextProv
		}
	}
	s.sortEntriesLocked()
	s.mu.Unlock()

	var row db.ProviderState
	var hasRow bool
	if s.st != nil {
		if r, err := s.st.Q.GetProviderState(ctx, id); err == nil {
			row, hasRow = r, true
		}
	}
	updated, ok := s.snapshotEntry(id)
	if !ok {
		return model.MetadataProviderInfo{}, apperr.NotFound("unknown provider " + id)
	}
	return updated.toAPI(row, hasRow), nil
}

// ReorderProviders sets sequential priorities (10, 20, ...) for the given provider IDs.
func (s *Service) ReorderProviders(ctx context.Context, ids []string) ([]model.MetadataProviderInfo, error) {
	if len(ids) == 0 {
		return nil, apperr.BadRequest("providerIds must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			return nil, apperr.BadRequest("duplicate or empty provider id: " + id)
		}
		if _, ok := s.findEntryLocked(id); !ok {
			return nil, apperr.BadRequest("unknown provider " + id)
		}
		seen[id] = true
	}

	now := time.Now().UnixMilli()
	if s.st != nil {
		if err := s.st.Tx(ctx, func(q *db.Queries) error {
			for i, id := range ids {
				p := int64((i + 1) * 10)
				if err := q.UpdateProviderPriority(ctx, db.UpdateProviderPriorityParams{
					Provider: id, Priority: &p, UpdatedAt: now,
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	for i, id := range ids {
		if e, ok := s.findEntryLocked(id); ok {
			p := (i + 1) * 10
			e.priorityOverride = &p
		}
	}
	s.sortEntriesLocked()

	states := s.loadStatesMap(ctx)
	out := make([]model.MetadataProviderInfo, 0, len(s.entries))
	for _, e := range s.entries {
		row, hasRow := states[e.desc.ID]
		out = append(out, e.toAPI(row, hasRow))
	}
	return out, nil
}

// ClearPause clears any persisted and in-memory pause/cooldown state for provider id.
func (s *Service) ClearPause(ctx context.Context, id string) (model.MetadataProviderInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.findEntryLocked(id)
	if !ok {
		return model.MetadataProviderInfo{}, apperr.NotFound("unknown provider " + id)
	}
	if s.st != nil {
		if err := s.st.WQ.ClearProviderPause(ctx, db.ClearProviderPauseParams{
			UpdatedAt: time.Now().UnixMilli(),
			Provider:  id,
		}); err != nil {
			return model.MetadataProviderInfo{}, err
		}
	}
	if pr, ok := entry.provider.(PauseResetter); ok {
		pr.ResetPause()
	}
	entry.lastError = ""

	var row db.ProviderState
	var hasRow bool
	if s.st != nil {
		if r, err := s.st.Q.GetProviderState(ctx, id); err == nil {
			row, hasRow = r, true
		}
	}
	return entry.toAPI(row, hasRow), nil
}

// TestProvider runs a non-mutating diagnostic probe against provider id (without writing library or state).
func (s *Service) TestProvider(ctx context.Context, id string, req model.TestMetadataProviderRequest) (model.TestMetadataProviderResponse, error) {
	entry, ok := s.snapshotEntry(id)
	if !ok {
		return model.TestMetadataProviderResponse{}, apperr.NotFound("unknown provider " + id)
	}

	var q Query
	if req.Isbn != nil && *req.Isbn != "" {
		isbn, valid := model.NormalizeISBN(*req.Isbn)
		if !valid {
			return model.TestMetadataProviderResponse{}, apperr.BadRequest("invalid ISBN")
		}
		q.ISBN = isbn
	}
	if req.Title != nil {
		q.Title = *req.Title
	}
	if req.Author != nil {
		q.Author = *req.Author
	}
	if q.ISBN == "" && q.Title == "" && q.Author == "" {
		q = entry.desc.SampleQuery
		if q.ISBN == "" && q.Title == "" && q.Author == "" {
			if entry.isWebnovelOnly() {
				q = Query{Title: "凡人修仙传", Author: "忘语"}
			} else {
				q = Query{Title: "Dune", Author: "Frank Herbert"}
			}
		}
	}
	if entry.isWebnovelOnly() {
		q.ISBN = ""
	}

	secrets := entry.secrets()
	if entry.desc.RequiresAuth && !entry.isConfigured() {
		hint := "Set " + strings.Join(entry.desc.AuthEnvVars, ", ") + " in the server environment."
		return model.TestMetadataProviderResponse{
			ProviderId: id,
			Ok:         false,
			Diagnosis: model.ProviderDiagnosis{
				Category: model.ProviderDiagnosisMissingCredentials,
				Message:  missingCredentialsReason(entry.desc),
				Hint:     &hint,
			},
		}, nil
	}
	if enabled, reason := entry.effectiveEnabled(); !enabled {
		hint := "Enable the provider via PATCH /api/v1/metadata/providers/" + id
		return model.TestMetadataProviderResponse{
			ProviderId: id,
			Ok:         false,
			Diagnosis: model.ProviderDiagnosis{
				Category: model.ProviderDiagnosisDisabled,
				Message:  cmp.Or(reason, "provider is disabled"),
				Hint:     &hint,
			},
		}, nil
	}

	probeProv := entry.provider
	if entry.factory != nil {
		isolated, err := entry.factory(entry.buildRuntimeConfig(entry.enabledOverride, entry.rateLimitOverride, entry.settings))
		if err != nil {
			return model.TestMetadataProviderResponse{}, apperr.BadRequest(err.Error())
		}
		probeProv = isolated
	} else if isolator, ok := probeProv.(interface{ SnapshotProbePause() func() }); ok {
		// Without a factory the live provider instance is probed; snapshot and restore its in-memory
		// HTTPClient pause window so diagnostic failures never affect production traffic.
		restore := isolator.SnapshotProbePause()
		defer restore()
	}

	testCtx, cancel := context.WithTimeout(ctx, perProviderTest)
	defer cancel()

	start := time.Now()
	cands, err := s.callProviderSearchSafely(testCtx, probeProv, id, q, secrets...)
	if err != nil {
		return model.TestMetadataProviderResponse{
			ProviderId: id,
			Ok:         false,
			DurationMs: time.Since(start).Milliseconds(),
			Diagnosis:  classifyDiagnosis(err, secrets...),
		}, nil
	}
	if len(cands) == 0 {
		return model.TestMetadataProviderResponse{
			ProviderId:     id,
			Ok:             false,
			DurationMs:     time.Since(start).Milliseconds(),
			CandidateCount: 0,
			Diagnosis: model.ProviderDiagnosis{
				Category: model.ProviderDiagnosisNoResults,
				Message:  "provider returned 0 candidates for the probe query",
			},
		}, nil
	}

	top := cands[0]
	fetchDetail := req.FetchDetail == nil || *req.FetchDetail
	if fetchDetail && top.ProviderID != "" {
		full, gerr := s.callProviderGetSafely(testCtx, probeProv, id, top.ProviderID, secrets...)
		if gerr != nil {
			diag := classifyDiagnosis(gerr, secrets...)
			hint := "Search returned candidates, but Get(" + top.ProviderID + ") failed"
			diag.Hint = &hint
			return model.TestMetadataProviderResponse{
				ProviderId:     id,
				Ok:             false,
				DurationMs:     time.Since(start).Milliseconds(),
				CandidateCount: len(cands),
				Diagnosis:      diag,
			}, nil
		}
		if full.Publisher == "" && top.Publisher != "" {
			full.Publisher = top.Publisher
		}
		if full.ISBN == "" && top.ISBN != "" {
			full.ISBN = top.ISBN
		}
		top = full
	}

	top.Score = scoreWithRank(&top, q, entry.desc.Capabilities.ISBN, 0, 1)
	if top.Provider == "" {
		top.Provider = id
	}
	apiTop := toAPI(&top)

	var coverProbe *model.CoverProbeResult
	if req.ProbeCover != nil && *req.ProbeCover && top.CoverURL != "" {
		coverProbe = s.probeCover(testCtx, probeProv, top.CoverURL, secrets...)
	}

	return model.TestMetadataProviderResponse{
		ProviderId:     id,
		Ok:             true,
		DurationMs:     time.Since(start).Milliseconds(),
		CandidateCount: len(cands),
		TopCandidate:   &apiTop,
		CoverProbe:     coverProbe,
		Diagnosis: model.ProviderDiagnosis{
			Category: model.ProviderDiagnosisOk,
			Message:  fmt.Sprintf("returned %d candidate(s)", len(cands)),
		},
	}, nil
}

func (s *Service) callProviderSearchSafely(ctx context.Context, p Provider, id string, q Query, secrets ...string) (cands []Candidate, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("scrape: provider probe search panic", "provider", id, "panic", r, "stack", string(debug.Stack()))
			cands = nil
			err = fmt.Errorf("%s: panic: %s", id, normalizeErrorSummary(RedactString(fmt.Sprint(r), secrets...), maxLastErrorLen))
		}
	}()
	return p.Search(ctx, q)
}

func (s *Service) callProviderGetSafely(ctx context.Context, p Provider, id, providerID string, secrets ...string) (cand Candidate, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("scrape: provider probe get panic", "provider", id, "panic", r, "stack", string(debug.Stack()))
			cand = Candidate{}
			err = fmt.Errorf("%s: panic: %s", id, normalizeErrorSummary(RedactString(fmt.Sprint(r), secrets...), maxLastErrorLen))
		}
	}()
	return p.Get(ctx, providerID)
}

func classifyDiagnosis(err error, secrets ...string) model.ProviderDiagnosis {
	msg := RedactString(err.Error(), secrets...)
	var ae *AuthError
	if errors.As(err, &ae) {
		diag := model.ProviderDiagnosis{Category: model.ProviderDiagnosisAuthFailed, Message: msg}
		if ae.StatusCode > 0 {
			diag.HttpStatus = new(ae.StatusCode)
		}
		diag.Hint = new("Verify the configured API key/token environment variable.")
		return diag
	}
	var abe *AntiBotError
	if errors.As(err, &abe) {
		diag := model.ProviderDiagnosis{Category: model.ProviderDiagnosisAntibotChallenge, Message: msg}
		if abe.StatusCode > 0 {
			diag.HttpStatus = new(abe.StatusCode)
		}
		diag.Hint = new("Upstream returned an anti-bot or CAPTCHA challenge; keep this source disabled or lower its rate limit.")
		return diag
	}
	var pe *PauseError
	if errors.As(err, &pe) {
		if strings.HasPrefix(pe.Reason, "unreachable") {
			return model.ProviderDiagnosis{Category: model.ProviderDiagnosisNetworkError, Message: msg}
		}
		diag := model.ProviderDiagnosis{Category: model.ProviderDiagnosisRateLimited, Message: msg}
		if pe.StatusCode > 0 {
			diag.HttpStatus = new(pe.StatusCode)
		}
		return diag
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		diag := model.ProviderDiagnosis{Category: model.ProviderDiagnosisUpstreamHTTPError, Message: msg}
		if ue.StatusCode > 0 {
			diag.HttpStatus = new(ue.StatusCode)
		}
		return diag
	}
	if errors.Is(err, ErrNotFound) {
		return model.ProviderDiagnosis{Category: model.ProviderDiagnosisNoResults, Message: msg}
	}
	var synJSON *json.SyntaxError
	var synXML *xml.SyntaxError
	if errors.As(err, &synJSON) || errors.As(err, &synXML) || strings.Contains(strings.ToLower(msg), "decode") {
		return model.ProviderDiagnosis{Category: model.ProviderDiagnosisDecodeError, Message: msg}
	}
	return model.ProviderDiagnosis{Category: model.ProviderDiagnosisNetworkError, Message: msg}
}

func (s *Service) probeCover(ctx context.Context, p Provider, rawURL string, secrets ...string) *model.CoverProbeResult {
	res := &model.CoverProbeResult{Url: rawURL, Ok: false}
	parsed, err := url.Parse(rawURL)
	if err != nil || !validCoverURL(parsed) {
		res.Error = new("invalid cover URL")
		return res
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		res.Error = new(RedactString(err.Error(), secrets...))
		return res
	}
	req.Header.Set("User-Agent", "BookRoom")
	applyCoverHeaders(req, p, parsed)

	resp, err := s.http.Do(req)
	if err != nil {
		res.Error = new(RedactString(err.Error(), secrets...))
		return res
	}
	defer resp.Body.Close()
	res.Status = new(resp.StatusCode)
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		res.ContentType = new(ct)
	}
	if resp.StatusCode != http.StatusOK {
		res.Error = new(fmt.Sprintf("HTTP %d", resp.StatusCode))
		return res
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		res.Error = new(RedactString(err.Error(), secrets...))
		return res
	}
	n := len(b)
	res.Bytes = &n
	ext := library.SniffImage(b)
	if ext == "" || len(b) < 1024 {
		res.Error = new("response is not a valid cover image")
		return res
	}
	res.Ok = true
	return res
}

// Search queries every usable source (or one) concurrently in priority rank order and returns scored candidates.
func (s *Service) Search(ctx context.Context, hash string, mq model.MetadataQuery) (model.CandidateList, error) {
	cur, _, err := s.lib.Metadata(ctx, hash)
	if err != nil {
		return model.CandidateList{}, err
	}
	q := Query{Title: cur.Title, ISBN: cur.ISBN}
	if len(cur.Authors) > 0 {
		q.Author = cur.Authors[0]
	}
	if mq.Title != nil {
		q.Title = *mq.Title
	}
	if mq.Author != nil {
		q.Author = *mq.Author
	}
	if mq.Isbn != nil {
		if *mq.Isbn == "" {
			q.ISBN = ""
		} else {
			isbn, ok := model.NormalizeISBN(*mq.Isbn)
			if !ok {
				return model.CandidateList{}, apperr.BadRequest("invalid ISBN")
			}
			q.ISBN = isbn
		}
	}

	targetWorkType := cur.WorkType
	if mq.WorkType != nil && *mq.WorkType != "" {
		targetWorkType = *mq.WorkType
	}
	filterProvider := ""
	if mq.Provider != nil {
		filterProvider = *mq.Provider
	}

	states := s.loadStatesMap(ctx)
	entries := s.snapshotEntries()
	type activeTask struct {
		entry *providerEntry
		rank  int
		query Query
	}
	var tasks []activeTask
	res := model.CandidateList{Candidates: []model.MetadataCandidate{}, Errors: []model.ProviderError{}}

	for _, e := range entries {
		if filterProvider != "" && e.desc.ID != filterProvider {
			continue
		}
		if ok, _ := e.effectiveEnabled(); !ok {
			continue
		}
		if filterProvider == "" && targetWorkType != "" && targetWorkType != model.WorkTypeUnknown {
			if targetWorkType == model.WorkTypeWebnovel && !e.supportsWorkType(model.WorkTypeWebnovel) {
				continue
			}
			if targetWorkType != model.WorkTypeWebnovel && e.isWebnovelOnly() {
				continue
			}
		}
		if row, ok := states[e.desc.ID]; ok && row.PausedUntil > 0 {
			until := time.UnixMilli(row.PausedUntil)
			if time.Now().Before(until) {
				res.Errors = append(res.Errors, model.ProviderError{
					Provider: e.desc.ID,
					Message:  "paused until the quota window rolls over or the source answers again",
					RetryAt:  &until,
				})
				continue
			}
		}
		pq := q
		if e.isWebnovelOnly() || (targetWorkType == model.WorkTypeWebnovel && e.supportsWorkType(model.WorkTypeWebnovel)) {
			pq.ISBN = "" // web-novel queries have no ISBNs
		}
		if pq.ISBN == "" && pq.Title == "" {
			continue
		}
		tasks = append(tasks, activeTask{entry: e, query: pq})
	}

	totalTasks := len(tasks)
	if totalTasks == 0 {
		return res, nil
	}
	for i := range tasks {
		tasks[i].rank = i
	}

	type scoredCandidate struct {
		cand     Candidate
		priority int
		id       string
	}
	dedupAndCapProvider := func(in []scoredCandidate, limit int) []scoredCandidate {
		if len(in) == 0 {
			return nil
		}
		slices.SortStableFunc(in, func(a, b scoredCandidate) int {
			return cmp.Compare(b.cand.Score, a.cand.Score)
		})
		seenPID := make(map[string]struct{}, len(in))
		seenISBN := make(map[string]struct{}, len(in))
		seenTitle := make(map[string]struct{}, len(in))
		out := make([]scoredCandidate, 0, min(len(in), limit))
		for _, item := range in {
			if item.cand.ProviderID != "" {
				if _, dup := seenPID[item.cand.ProviderID]; dup {
					continue
				}
			}
			if item.cand.ISBN != "" {
				if _, dup := seenISBN[item.cand.ISBN]; dup {
					continue
				}
			}
			titleKey := normalizedTitleAuthorKey(item.cand.Title, item.cand.Authors)
			if item.cand.ISBN == "" && titleKey != "" {
				if _, dup := seenTitle[titleKey]; dup {
					continue
				}
			}
			if item.cand.ProviderID != "" {
				seenPID[item.cand.ProviderID] = struct{}{}
			}
			if item.cand.ISBN != "" {
				seenISBN[item.cand.ISBN] = struct{}{}
			}
			if item.cand.ISBN == "" && titleKey != "" {
				seenTitle[titleKey] = struct{}{}
			}
			out = append(out, item)
			if len(out) >= limit {
				break
			}
		}
		return out
	}

	var (
		mu          sync.Mutex
		scored      []scoredCandidate
		errList     = slices.Clone(res.Errors)
		finished    = make([]bool, totalTasks)
		searchEnded bool
		wg          sync.WaitGroup
	)

	totalTimeout := s.effectiveSearchTotalTimeout()
	perProvTimeout := s.effectivePerProviderSearch()
	if s.searchTotalBudgetOverride <= 0 {
		// Scale the total budget to the actual number of dispatch waves so a large provider set is not
		// prematurely cut off; explicit test overrides keep full control.
		waves := (totalTasks + searchConcurrency - 1) / searchConcurrency
		if adaptive := perProvTimeout * time.Duration(waves); adaptive > totalTimeout {
			totalTimeout = adaptive
		}
	}
	searchCtx, searchCancel := context.WithTimeout(ctx, totalTimeout)
	defer searchCancel()

	runTask := func(task activeTask) {
		defer func() {
			mu.Lock()
			finished[task.rank] = true
			mu.Unlock()
		}()
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("scrape: provider search panic", "provider", task.entry.desc.ID, "rank", task.rank, "panic", r, "stack", string(debug.Stack()))
				secrets := task.entry.secrets()
				panicErr := fmt.Errorf("%s: panic: %v", task.entry.desc.ID, r)
				mu.Lock()
				defer mu.Unlock()
				if searchEnded {
					return
				}
				s.recordError(searchCtx, task.entry.desc.ID, panicErr, secrets...)
				errList = append(errList, model.ProviderError{
					Provider: task.entry.desc.ID,
					Message:  normalizeErrorSummary(RedactString(panicErr.Error(), secrets...), maxLastErrorLen),
				})
			}
		}()

		pCtx, cancel := context.WithTimeout(searchCtx, perProvTimeout)
		defer cancel()

		found, err := task.entry.provider.Search(pCtx, task.query)
		secrets := task.entry.secrets()
		if err != nil {
			err = RedactError(err, secrets...)
			mu.Lock()
			defer mu.Unlock()
			if searchEnded {
				return
			}
			pe := providerError(searchCtx, s, task.entry.desc.ID, err, secrets...)
			errList = append(errList, pe)
			return
		}
		mu.Lock()
		if !searchEnded {
			s.clearError(searchCtx, task.entry.desc.ID)
		}
		mu.Unlock()

		prio := task.entry.effectivePriority()
		supportsISBN := task.entry.desc.Capabilities.ISBN
		providerCands := make([]scoredCandidate, 0, len(found))
		for i := range found {
			if found[i].Provider == "" {
				found[i].Provider = task.entry.desc.ID
			}
			found[i].Score = scoreWithRank(&found[i], task.query, supportsISBN, task.rank, totalTasks)
			providerCands = append(providerCands, scoredCandidate{cand: found[i], priority: prio, id: task.entry.desc.ID})
		}
		providerCands = dedupAndCapProvider(providerCands, maxCandidatesPerProvider)
		if len(providerCands) > 0 {
			mu.Lock()
			if !searchEnded {
				scored = append(scored, providerCands...)
			}
			mu.Unlock()
		}
	}

	workerCount := min(searchConcurrency, totalTasks)
	taskCh := make(chan activeTask)
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskCh {
				runTask(task)
			}
		}()
	}

	dispatchedCount := 0
dispatchLoop:
	for _, t := range tasks {
		select {
		case taskCh <- t:
			dispatchedCount++
		case <-searchCtx.Done():
			break dispatchLoop
		}
	}
	close(taskCh)

	if dispatchedCount < totalTasks {
		for _, t := range tasks[dispatchedCount:] {
			s.log.Warn("scrape: provider not scheduled before search deadline",
				"provider", t.entry.desc.ID, "rank", t.rank, "total_tasks", totalTasks)
		}
		mu.Lock()
		for _, t := range tasks[dispatchedCount:] {
			errList = append(errList, model.ProviderError{
				Provider: t.entry.desc.ID,
				Message:  "not_scheduled: search budget exhausted before provider could be dispatched",
			})
		}
		mu.Unlock()
	}

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(workersDone)
	}()

	select {
	case <-workersDone:
	case <-searchCtx.Done():
		grace := time.NewTimer(s.effectiveSearchWaitSlack())
		select {
		case <-workersDone:
			grace.Stop()
		case <-grace.C:
			s.log.Warn("scrape: hard timeout reached with stalled providers", "timeout", totalTimeout)
		}
	}

	mu.Lock()
	searchEnded = true
	searchCancel()
	for i := range dispatchedCount {
		if !finished[i] {
			errList = append(errList, model.ProviderError{
				Provider: tasks[i].entry.desc.ID,
				Message:  fmt.Sprintf("timeout: provider exceeded %s per-provider search budget", perProvTimeout),
			})
		}
	}
	scoredCopy := slices.Clone(scored)
	res.Errors = slices.Clone(errList)
	mu.Unlock()

	slices.SortStableFunc(scoredCopy, func(a, b scoredCandidate) int {
		if c := cmp.Compare(b.cand.Score, a.cand.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(a.priority, b.priority); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	if len(scoredCopy) > maxTotalCandidates {
		scoredCopy = scoredCopy[:maxTotalCandidates]
	}
	for i := range scoredCopy {
		res.Candidates = append(res.Candidates, toAPI(&scoredCopy[i].cand))
	}
	return res, nil
}

func normalizedTitleAuthorKey(title string, authors []string) string {
	nt := normalize(title)
	if nt == "" {
		return ""
	}
	if len(authors) == 0 {
		return nt
	}
	normAuthors := make([]string, 0, len(authors))
	for _, a := range authors {
		na := store.NormWorkAuthor(a)
		if na == "" {
			na = normalize(a)
		}
		if na != "" {
			normAuthors = append(normAuthors, na)
		}
	}
	if len(normAuthors) == 0 {
		return nt
	}
	slices.Sort(normAuthors)
	return nt + "::" + strings.Join(normAuthors, ",")
}

func providerError(ctx context.Context, s *Service, id string, err error, secrets ...string) model.ProviderError {
	err = RedactError(err, secrets...)
	pe := model.ProviderError{
		Provider: id,
		Message:  normalizeErrorSummary(err.Error(), maxLastErrorLen),
	}
	var qe *PauseError
	if errors.As(err, &qe) {
		clamped := *qe
		clamped.RetryAt = clampRetryAt(time.Now(), qe.RetryAt)
		if !clamped.RetryAt.IsZero() {
			s.pause(ctx, &clamped, secrets...)
			pe.RetryAt = &clamped.RetryAt
		} else {
			s.recordError(ctx, id, err, secrets...)
		}
	} else {
		s.recordError(ctx, id, err, secrets...)
	}
	return pe
}

// Apply fetches a candidate, downloads its cover and writes the chosen fields, locked.
func (s *Service) Apply(ctx context.Context, userID, hash string, req model.ApplyMetadataRequest) (model.Book, error) {
	entry, ok := s.snapshotEntry(req.Provider)
	if !ok {
		return model.Book{}, apperr.BadRequest("unknown provider " + req.Provider)
	}
	if ok, reason := entry.effectiveEnabled(); !ok {
		return model.Book{}, apperr.BadRequest(entry.desc.ID + " is disabled: " + reason)
	}
	if _, _, err := s.lib.Metadata(ctx, hash); err != nil {
		return model.Book{}, err
	}
	if until := s.pausedUntil(ctx, entry.desc.ID); time.Now().Before(until) {
		return model.Book{}, rateLimitedError(&PauseError{Provider: entry.desc.ID, RetryAt: until})
	}
	getCtx, getCancel := context.WithTimeout(ctx, s.effectivePerProviderAutoFill())
	c, err := entry.provider.Get(getCtx, req.ProviderId)
	getCancel()
	secrets := entry.secrets()
	if errors.Is(err, ErrNotFound) {
		return model.Book{}, apperr.NotFound("the source has no record " + req.ProviderId)
	}
	if err != nil {
		err = RedactError(err, secrets...)
		var qe *PauseError
		if errors.As(err, &qe) {
			clamped := *qe
			clamped.RetryAt = clampRetryAt(time.Now(), qe.RetryAt)
			if !clamped.RetryAt.IsZero() {
				s.pause(ctx, &clamped, secrets...)
				return model.Book{}, rateLimitedError(&clamped)
			}
			s.recordError(ctx, entry.desc.ID, err, secrets...)
			return model.Book{}, apperr.Upstream(entry.desc.Name+" failed", err)
		}
		s.recordError(ctx, entry.desc.ID, err, secrets...)
		return model.Book{}, apperr.Upstream(entry.desc.Name+" failed", err)
	}
	s.clearError(ctx, entry.desc.ID)

	var fields []model.MetadataField
	if req.Fields != nil {
		fields = *req.Fields
	}
	wantCover := len(fields) == 0 || slices.Contains(fields, model.MetadataFieldCover)
	if wantCover && c.CoverURL != "" {
		c.Cover, c.CoverExt = s.fetchCover(ctx, entry.provider, c.CoverURL)
	}
	if c.WorkType == "" {
		c.WorkType = entry.provider.WorkType()
	}
	if _, err := s.lib.ApplyMetadata(ctx, hash, &c.Metadata, fields, true, entry.desc.ID+":"+c.ProviderID); err != nil {
		return model.Book{}, err
	}
	return s.lib.Get(ctx, userID, hash)
}

func applyCoverHeaders(req *http.Request, p Provider, u *url.URL) {
	if p == nil || u == nil {
		return
	}
	chp, ok := p.(CoverHeaderProvider)
	if !ok {
		return
	}
	for k, vs := range chp.CoverHeaders(u) {
		if len(vs) > 0 {
			req.Header[k] = append([]string(nil), vs...)
		}
	}
}

// fetchCover downloads a cover image (<=10 MiB); failures just mean no cover.
func (s *Service) fetchCover(ctx context.Context, p Provider, u string) ([]byte, string) {
	parsed, err := url.Parse(u)
	if err != nil || !validCoverURL(parsed) {
		return nil, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, ""
	}
	req.Header.Set("User-Agent", "BookRoom")
	applyCoverHeaders(req, p, parsed)

	resp, err := s.http.Do(req)
	if err != nil {
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ""
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, ""
	}
	ext := library.SniffImage(b)
	// Open Library answers a 1x1 placeholder GIF for missing covers.
	if ext == "" || len(b) < 1024 {
		return nil, ""
	}
	return b, ext
}

// Enqueue schedules automatic gap filling now while guarding against resetting attempts in tight failure loops.
func (s *Service) Enqueue(ctx context.Context, hash string) (model.ScrapeJob, error) {
	if !s.lib.AutoScrape() {
		return model.ScrapeJob{}, apperr.Conflict("automatic metadata scraping is disabled")
	}
	workID, err := s.lib.WorkIDForHash(ctx, hash)
	if err != nil {
		return model.ScrapeJob{}, err
	}
	now := time.Now()
	if s.st != nil {
		existing, getErr := s.st.Q.GetScrapeJob(ctx, workID)
		if getErr == nil {
			updatedAt := time.UnixMilli(existing.UpdatedAt)
			if (existing.Status == string(model.ScrapeJobFailed) || existing.Attempts >= maxAttempts) && now.Sub(updatedAt) < enqueueFailedCooldown {
				return model.ScrapeJob{}, apperr.Conflict("metadata scrape job recently failed repeatedly; retry later")
			}
			if existing.Attempts > 0 {
				if now.Sub(updatedAt) < enqueueRetryCooldown {
					nextRun := time.UnixMilli(existing.NextRunAt)
					return model.ScrapeJob{
						Hash:      hash,
						WorkId:    &workID,
						Status:    model.ScrapeJobStatus(existing.Status),
						NextRunAt: &nextRun,
					}, nil
				}
				nextAttempts := existing.Attempts
				if existing.Status == string(model.ScrapeJobFailed) || nextAttempts >= maxAttempts {
					nextAttempts = maxAttempts - 1
				}
				if err := s.st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
					WorkID:    workID,
					Status:    string(model.ScrapeJobPending),
					Attempts:  nextAttempts,
					NextRunAt: now.UnixMilli(),
					LastError: existing.LastError,
					UpdatedAt: now.UnixMilli(),
				}); err != nil {
					return model.ScrapeJob{}, err
				}
				s.Wake()
				return model.ScrapeJob{Hash: hash, WorkId: &workID, Status: model.ScrapeJobPending, NextRunAt: &now}, nil
			}
		} else if !store.IsNotFound(getErr) {
			return model.ScrapeJob{}, getErr
		}
	}
	if err := s.st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{WorkID: workID, NextRunAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}); err != nil {
		return model.ScrapeJob{}, err
	}
	s.Wake()
	return model.ScrapeJob{Hash: hash, WorkId: &workID, Status: model.ScrapeJobPending, NextRunAt: &now}, nil
}

func rateLimitedError(qe *PauseError) *apperr.Error {
	ae := apperr.New(http.StatusTooManyRequests, "rate-limited", qe.Error())
	secs := max(1, int(math.Ceil(time.Until(qe.RetryAt).Seconds())))
	ae.Header = http.Header{"Retry-After": {strconv.Itoa(secs)}}
	return ae
}

// Wake makes the worker look for due jobs now.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run processes due jobs until ctx ends.
func (s *Service) Run(ctx context.Context) {
	for {
		job, err := s.st.Q.NextDueScrapeJob(ctx, time.Now().UnixMilli())
		if err == nil {
			s.processSafely(ctx, job)
		} else if !store.IsNotFound(err) && ctx.Err() == nil {
			s.log.Error("scrape: next job", "err", err)
		}
		wait := s.interval
		if err != nil {
			wait = time.Minute // idle: poll rarely, Enqueue wakes us
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(wait):
		}
	}
}

func (s *Service) processSafely(ctx context.Context, job db.ScrapeJob) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("scrape: worker process panic", "work_id", job.WorkID, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	s.process(ctx, job)
}

func (s *Service) process(ctx context.Context, job db.ScrapeJob) {
	status, err := s.autoFill(ctx, job.WorkID)
	now := time.Now()
	upd := db.UpdateScrapeJobParams{WorkID: job.WorkID, Status: status, Attempts: job.Attempts, NextRunAt: job.NextRunAt, UpdatedAt: now.UnixMilli()}
	var qe *PauseError
	switch {
	case errors.As(err, &qe):
		retryAt := clampRetryAt(now, qe.RetryAt)
		if retryAt.IsZero() {
			retryAt = now.Add(time.Minute)
		}
		upd.Status, upd.NextRunAt = string(model.ScrapeJobPending), retryAt.UnixMilli()
		upd.LastError = normalizeErrorSummary(RedactString(err.Error()), maxLastErrorLen)
	case err != nil:
		upd.Attempts++
		upd.LastError = normalizeErrorSummary(RedactString(err.Error()), maxLastErrorLen)
		if upd.Attempts >= maxAttempts {
			upd.Status = string(model.ScrapeJobFailed)
		} else {
			upd.Status = string(model.ScrapeJobPending)
			upd.NextRunAt = now.Add(time.Duration(math.Pow(2, float64(upd.Attempts))) * 5 * time.Minute).UnixMilli()
		}
	}
	if err := s.st.WQ.UpdateScrapeJob(ctx, upd); err != nil && ctx.Err() == nil {
		s.log.Error("scrape: update job", "work_id", job.WorkID, "err", err)
	}
	if err != nil && qe == nil {
		s.log.Warn("scrape: auto fill", "work_id", job.WorkID, "err", err)
	}
}

func hasCoreGaps(cur model.Metadata, hasCover bool) bool {
	return cur.Description == "" || cur.Publisher == "" || cur.Language == "" || len(cur.Authors) == 0 || !hasCover
}

// autoFill cascades through enabled sources in priority order within a bounded total budget and attempt cap,
// filling empty, unlocked fields from exact matches (ISBN for published/non-webnovel books; title+author for web novels).
// Webnovel and published sources are never mixed.
func (s *Service) autoFill(ctx context.Context, workID string) (string, error) {
	fillCtx, fillCancel := context.WithTimeout(ctx, s.effectiveAutoFillBudget())
	defer fillCancel()

	cur, hasCover, err := s.lib.WorkMetadata(fillCtx, workID)
	if ae, ok := apperr.As(err); ok && ae.Status == http.StatusNotFound {
		return string(model.ScrapeJobDone), nil // deleted meanwhile
	}
	if err != nil {
		return "", err
	}

	var paused *PauseError
	var lastErr error
	matched := false
	attemptedHealthy := 0
	healthyAnswered := false
	attemptedTotal := 0
	maxProviders := s.effectiveAutoFillMaxProviders()
	perProvTimeout := s.effectivePerProviderAutoFill()
	wait := func(pe *PauseError) {
		if paused == nil || pe.RetryAt.Before(paused.RetryAt) {
			paused = pe
		}
	}

	states := s.loadStatesMap(fillCtx)
	entries := s.snapshotEntries()
	for _, e := range entries {
		if fillCtx.Err() != nil || attemptedTotal >= maxProviders {
			break
		}
		if ok, _ := e.effectiveEnabled(); !ok {
			continue
		}
		var q Query
		var webnovel bool
		canPublished := !e.isWebnovelOnly()
		canWebnovel := e.supportsWorkType(model.WorkTypeWebnovel)

		switch {
		case canPublished && cur.ISBN != "" && cur.WorkType != model.WorkTypeWebnovel:
			if cur.WorkType != "" && cur.WorkType != model.WorkTypeUnknown && !e.supportsWorkType(cur.WorkType) && !e.supportsWorkType(model.WorkTypePublished) {
				continue
			}
			q = Query{ISBN: cur.ISBN}
			webnovel = false
		case canWebnovel && cur.ISBN == "" && (cur.WorkType == "" || cur.WorkType == model.WorkTypeUnknown || cur.WorkType == model.WorkTypeWebnovel) && cur.Title != "" && len(cur.Authors) > 0:
			q = Query{Title: cur.Title, Author: cur.Authors[0]}
			webnovel = true
		default:
			continue
		}

		if row, ok := states[e.desc.ID]; ok && row.PausedUntil > 0 {
			until := time.UnixMilli(row.PausedUntil)
			if time.Now().Before(until) {
				wait(&PauseError{Provider: e.desc.ID, RetryAt: until})
				continue
			}
		}

		attemptedTotal++
		pCtx, cancel := context.WithTimeout(fillCtx, perProvTimeout)
		done, err := s.runFillFrom(pCtx, e, workID, q, webnovel, hasCover)
		cancel()
		secrets := e.secrets()
		var pe *PauseError
		switch {
		case errors.As(err, &pe):
			pe = RedactError(pe, secrets...).(*PauseError)
			clamped := *pe
			clamped.RetryAt = clampRetryAt(time.Now(), pe.RetryAt)
			if !clamped.RetryAt.IsZero() {
				s.pause(ctx, &clamped, secrets...)
				wait(&clamped)
			} else {
				s.recordError(ctx, e.desc.ID, pe, secrets...)
				lastErr = pe
			}
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
			// Overall/per-provider search budget exhaustion is not an upstream provider failure: never
			// persist it to provider_state.last_error.
			if fillCtx.Err() != nil {
				lastErr = fillCtx.Err()
			} else if err != nil {
				lastErr = err
			}
			s.log.Warn("scrape: provider fill budget exceeded", "provider", e.desc.ID, "work_id", workID, "err", lastErr)
		case err != nil:
			attemptedHealthy++
			err = RedactError(err, secrets...)
			s.recordError(ctx, e.desc.ID, err, secrets...)
			s.log.Warn("scrape: provider failed, trying next", "provider", e.desc.ID, "work_id", workID, "err", err)
			lastErr = err
		case done:
			attemptedHealthy++
			healthyAnswered = true
			matched = true
			s.clearError(ctx, e.desc.ID)
			if updated, cov, werr := s.lib.WorkMetadata(fillCtx, workID); werr == nil {
				cur, hasCover = updated, cov
			}
			if !hasCoreGaps(cur, hasCover) {
				return string(model.ScrapeJobDone), nil
			}
		default:
			attemptedHealthy++
			healthyAnswered = true
			s.clearError(ctx, e.desc.ID)
		}
	}

	if matched {
		return string(model.ScrapeJobDone), nil
	}
	if paused != nil && attemptedHealthy == 0 {
		return "", paused
	}
	if fillCtx.Err() != nil {
		return "", fillCtx.Err()
	}
	if lastErr != nil && !healthyAnswered {
		return "", lastErr
	}
	return string(model.ScrapeJobNoMatch), nil
}

func (s *Service) runFillFrom(ctx context.Context, e *providerEntry, workID string, q Query, webnovel, hasCover bool) (bool, error) {
	type result struct {
		done bool
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("scrape: provider autofill panic", "provider", e.desc.ID, "work_id", workID, "panic", r, "stack", string(debug.Stack()))
				ch <- result{err: fmt.Errorf("%s: panic: %v", e.desc.ID, r)}
			}
		}()
		done, err := s.fillFrom(ctx, e, workID, q, webnovel, hasCover)
		ch <- result{done: done, err: err}
	}()
	select {
	case r := <-ch:
		return r.done, r.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// fillFrom asks one source and applies its first exact match; done reports whether something matched.
func (s *Service) fillFrom(ctx context.Context, e *providerEntry, workID string, q Query, webnovel, hasCover bool) (bool, error) {
	cands, err := e.provider.Search(ctx, q)
	if err != nil {
		return false, err
	}
	for i := range cands {
		if !exactMatch(&cands[i], q, webnovel) {
			continue
		}
		full, err := e.provider.Get(ctx, cands[i].ProviderID)
		if err != nil {
			return false, err
		}
		if full.WorkType == "" {
			full.WorkType = e.provider.WorkType()
		}
		if webnovel && full.WorkType == model.WorkTypePublished {
			continue
		}
		if !webnovel && full.WorkType == model.WorkTypeWebnovel {
			continue
		}
		if !webnovel && full.ISBN == "" {
			full.ISBN = q.ISBN // an edition lookup may omit the ISBN it was found by
		}
		if !exactMatch(&full, q, webnovel) {
			continue
		}
		if full.Publisher == "" && cands[i].Publisher != "" {
			full.Publisher = cands[i].Publisher
		}
		if !hasCover && full.CoverURL != "" {
			full.Cover, full.CoverExt = s.fetchCover(ctx, e.provider, full.CoverURL)
		}
		if _, err := s.lib.ApplyWorkMetadata(ctx, workID, &full.Metadata, nil, false, e.desc.ID+":"+full.ProviderID); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func exactMatch(c *Candidate, q Query, webnovel bool) bool {
	if !webnovel {
		return q.ISBN != "" && c.ISBN == q.ISBN
	}
	if normalize(c.Title) != normalize(q.Title) {
		return false
	}
	qAuth := store.NormWorkAuthor(q.Author)
	if qAuth == "" {
		qAuth = normalize(q.Author)
	}
	for _, a := range c.Authors {
		cAuth := store.NormWorkAuthor(a)
		if cAuth == "" {
			cAuth = normalize(a)
		}
		if cAuth != "" && cAuth == qAuth {
			return true
		}
	}
	return false
}

// normalize applies NFKC folding, lowercasing, and keeps letters and numbers.
func normalize(s string) string {
	return store.FoldAlnumNFKC(s)
}

// similarity is the Dice coefficient of character bigrams with containment support for short CJK titles.
func similarity(a, b string) float64 {
	a, b = normalize(a), normalize(b)
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1
	}
	ra, rb := []rune(a), []rune(b)
	grams := func(r []rune) map[string]int {
		m := map[string]int{}
		if len(r) == 1 {
			m[string(r)]++
		}
		for i := 0; i+1 < len(r); i++ {
			m[string(r[i:i+2])]++
		}
		return m
	}
	ga, gb := grams(ra), grams(rb)
	inter, total := 0, 0
	for g, n := range ga {
		inter += min(n, gb[g])
		total += n
	}
	for _, n := range gb {
		total += n
	}
	dice := 2 * float64(inter) / float64(total)

	minLen, maxLen := min(len(ra), len(rb)), max(len(ra), len(rb))
	if strings.Contains(a, b) || strings.Contains(b, a) {
		ratio := float64(minLen) / float64(maxLen)
		if minLen >= 2 {
			dice = max(dice, 0.5+0.4*ratio)
		} else if minLen == 1 && (unicode.Is(unicode.Han, ra[0]) || unicode.Is(unicode.Han, rb[0])) {
			dice = max(dice, 0.35+0.45*ratio)
		}
	}
	return dice
}

func authorSimilarity(a, b string) float64 {
	na := store.NormWorkAuthor(a)
	if na == "" {
		na = normalize(a)
	}
	nb := store.NormWorkAuthor(b)
	if nb == "" {
		nb = normalize(b)
	}
	return similarity(na, nb)
}

func scoreWithRank(c *Candidate, q Query, supportsISBN bool, rank, total int) int {
	s := 30.0
	if q.ISBN != "" {
		switch {
		case c.ISBN == q.ISBN:
			s += 40
		case c.ISBN != "" || supportsISBN:
			s -= 40
		}
	}
	s += 25 * similarity(c.Title, q.Title)
	if q.Author == "" {
		s += 15
	} else {
		best := 0.0
		for _, a := range c.Authors {
			best = math.Max(best, authorSimilarity(a, q.Author))
		}
		s += 15 * best
	}
	if c.CoverURL != "" {
		s += 10
	}
	if total <= 1 {
		s += 4
	} else if rank >= 0 && rank < total {
		s += 4 * float64(total-1-rank) / float64(total-1)
	}
	return int(math.Round(math.Max(0, math.Min(100, s))))
}

func validateBaseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return errors.New("baseUrl must be a valid http or https URL without credentials")
	}
	host := parsed.Hostname()
	if host == "" || strings.Contains(host, "%") {
		return errors.New("baseUrl host is invalid")
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") {
		return errors.New("baseUrl must not point to localhost")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return errors.New("baseUrl must not point to loopback or private network addresses")
		}
	}
	return nil
}

func toAPI(c *Candidate) model.MetadataCandidate {
	m := model.MetadataCandidate{
		Provider: c.Provider, ProviderId: c.ProviderID, WorkType: c.WorkType, Title: c.Title,
		Authors: nonNil(c.Authors), Tags: nonNil(c.Tags), Score: c.Score, SeriesIndex: c.SeriesIndex, Webnovel: c.Webnovel,
		Series: opt(c.Series), Description: opt(c.Description), Publisher: opt(c.Publisher), Published: opt(c.Published),
		Language: opt(c.Language), Isbn: opt(c.ISBN), CoverUrl: opt(c.CoverURL), SourceUrl: opt(c.SourceURL), PageCount: c.PageCount,
	}
	if m.WorkType == "" {
		m.WorkType = model.WorkTypeUnknown
	}
	return m
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
