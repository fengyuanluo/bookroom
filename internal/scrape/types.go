// Package scrape fills book metadata from external sources (docs/adr/0006-embedded-metadata-first.md):
// manual search-and-apply through the API, and a background worker that fills empty fields only on an exact
// match (ISBN for published books, title and author on web-novel sources).
package scrape

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"bookroom/internal/model"
)

// Risk level constants for Descriptor.RiskLevel.
const (
	RiskOfficial  = "official"
	RiskCommunity = "community"
	RiskScraping  = "scraping"
)

// Query is what a metadata source is asked for.
type Query struct {
	Title  string
	Author string
	ISBN   string
}

// Candidate is one source record returned by Search or Get.
type Candidate struct {
	model.Metadata
	Provider   string
	ProviderID string
	CoverURL   string
	SourceURL  string
	Score      int
}

// Provider is one metadata source.
type Provider interface {
	ID() string
	Name() string
	WorkType() model.WorkType
	// Enabled reports whether the source is configured; reason explains why not.
	Enabled() (ok bool, reason string)
	Search(ctx context.Context, q Query) ([]Candidate, error)
	Get(ctx context.Context, id string) (Candidate, error)
}

// ProviderCapabilities declares what features a provider supports.
type ProviderCapabilities struct {
	ISBN        bool
	TitleAuthor bool
	Cover       bool
	Series      bool
	Webnovel    bool
}

// SettingField describes a single configuration knob for a provider.
// Fields with Secret=true are never stored in SQLite or returned in API responses;
// they must be injected via EnvVar.
type SettingField struct {
	Key          string
	Label        string
	Type         string // "string", "bool", "number"
	Description  string
	Secret       bool
	EnvVar       string
	DefaultValue string
}

// Descriptor holds static self-description metadata for a registered provider plugin.
type Descriptor struct {
	ID               string
	Name             string
	Description      string
	WorkType         model.WorkType
	WorkTypes        []model.WorkType
	Languages        []string
	DefaultPriority  int
	DefaultEnabled   bool
	DefaultRateLimit float64
	RequiresAuth     bool
	AuthEnvVars      []string
	RiskLevel        string // "official" | "community" | "scraping"
	Capabilities     ProviderCapabilities
	SourceProject    string
	DocsURL          string
	SettingsSchema   []SettingField
	SampleQuery      Query
}

// RuntimeConfig carries resolved environment variables and non-secret runtime overrides
// passed to a provider Factory.
type RuntimeConfig struct {
	Env       func(string) string
	Enabled   *bool
	RateLimit float64
	Settings  map[string]string
	BaseURL   string
}

// GetEnv looks up an environment variable via Env (supporting both full BOOKROOM_* names
// and short suffixes).
func (rc RuntimeConfig) GetEnv(name string) string {
	if rc.Env == nil || name == "" {
		return ""
	}
	if v := rc.Env(name); v != "" {
		return v
	}
	if !strings.HasPrefix(name, "BOOKROOM_") {
		return rc.Env("BOOKROOM_" + name)
	}
	return ""
}

// Setting returns the non-secret runtime setting for key, falling back to envVar and then def.
func (rc RuntimeConfig) Setting(key, envVar, def string) string {
	if rc.Settings != nil {
		if v, ok := rc.Settings[key]; ok && v != "" {
			return v
		}
	}
	if v := rc.GetEnv(envVar); v != "" {
		return v
	}
	return def
}

// ResolveEnabled computes the effective enabled boolean from runtime override, envVar, and def.
func (rc RuntimeConfig) ResolveEnabled(envVar string, def bool) bool {
	if rc.Enabled != nil {
		return *rc.Enabled
	}
	if raw := strings.TrimSpace(rc.GetEnv(envVar)); raw != "" {
		if b, err := strconv.ParseBool(raw); err == nil {
			return b
		}
	}
	return def
}

// Rate returns the effective rate limit (requests/sec), falling back to def.
func (rc RuntimeConfig) Rate(def float64) float64 {
	if rc.RateLimit > 0 {
		return rc.RateLimit
	}
	if def > 0 {
		return def
	}
	return 1
}

// Factory constructs a Provider instance from resolved runtime configuration.
type Factory func(RuntimeConfig) (Provider, error)

// Describable is an optional interface implemented by providers that carry a rich Descriptor.
type Describable interface {
	Descriptor() Descriptor
}

// Configurable is an optional interface for providers that support runtime reconfiguration.
type Configurable interface {
	Configure(RuntimeConfig) error
}

// CoverHeaderProvider is an optional interface for providers whose cover URLs require specific
// request headers (such as Referer) on whitelisted CDN domains.
type CoverHeaderProvider interface {
	CoverHeaders(u *url.URL) http.Header
}

// PauseResetter is an optional interface implemented by providers/clients to clear in-memory pause windows.
type PauseResetter interface {
	ResetPause()
}

// RuntimeStateAdopter is implemented by providers that can carry live
// runtime state (limiter debt, pause window, failure count, dynamic
// secrets/tokens) across a factory rebuild so a config update does not
// reset upstream protection state (F-38).
type RuntimeStateAdopter interface {
	AdoptRuntimeStateFrom(old Provider, rateLimit float64)
}

// ErrNotFound means the source has no such record.
var ErrNotFound = errors.New("scrape: record not found")

// PauseError means the source cannot be used until RetryAt: its quota is spent, or it is unreachable.
type PauseError struct {
	Provider   string
	RetryAt    time.Time
	Reason     string
	StatusCode int
}

func (e *PauseError) Error() string {
	reason := e.Reason
	if reason == "" {
		reason = "quota exhausted"
	}
	return fmt.Sprintf("%s: %s until %s", e.Provider, reason, e.RetryAt.Format(time.RFC3339))
}

// AuthError indicates missing, rejected, or invalid provider credentials (e.g. HTTP 401).
type AuthError struct {
	Provider   string
	StatusCode int
	Message    string
	Err        error
}

func (e *AuthError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: auth failed (HTTP %d): %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s: auth failed (HTTP %d)", e.Provider, e.StatusCode)
}

func (e *AuthError) Unwrap() error { return e.Err }

// AntiBotError indicates the upstream returned an anti-bot or CAPTCHA challenge (e.g. HTTP 403/418).
type AntiBotError struct {
	Provider   string
	StatusCode int
	Reason     string
	Err        error
}

func (e *AntiBotError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("%s: anti-bot challenge (HTTP %d): %s", e.Provider, e.StatusCode, e.Reason)
	}
	return fmt.Sprintf("%s: anti-bot challenge (HTTP %d)", e.Provider, e.StatusCode)
}

func (e *AntiBotError) Unwrap() error { return e.Err }

// UpstreamError represents an unexpected non-2xx HTTP error from an upstream metadata source.
type UpstreamError struct {
	Provider   string
	StatusCode int
	Message    string
	Err        error
}

func (e *UpstreamError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s: HTTP %d", e.Provider, e.StatusCode)
}

func (e *UpstreamError) Unwrap() error { return e.Err }
