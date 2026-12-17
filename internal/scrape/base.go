package scrape

import (
	"fmt"
	"net/http"
	"strings"

	"bookroom/internal/model"
)

type baseRuntimeTarget interface {
	Provider
	applyRuntime(RuntimeConfig)
}

type baseURLSetter interface {
	SetBaseURL(string)
}

// BaseProvider implements the common Provider, Describable, PauseResetter, and
// On-gated Enabled behavior shared across built-in metadata providers.
type BaseProvider struct {
	desc   Descriptor
	On     bool
	Base   string
	client *HTTPClient
}

// NewBase constructs a BaseProvider and its configured *HTTPClient.
func NewBase(desc Descriptor, enabled bool, base, ua string, secrets ...string) (BaseProvider, *HTTPClient) {
	c := NewHTTPClient(desc.ID, desc.DefaultRateLimit, ua, secrets...)
	return BaseProvider{
		desc:   desc,
		On:     enabled,
		Base:   strings.TrimRight(strings.TrimSpace(base), "/"),
		client: c,
	}, c
}

func (b *BaseProvider) ID() string               { return b.desc.ID }
func (b *BaseProvider) Name() string             { return b.desc.Name }
func (b *BaseProvider) WorkType() model.WorkType { return b.desc.WorkType }
func (b *BaseProvider) Descriptor() Descriptor   { return b.desc }

// ResetPause clears any rate-limit or error cooldown window on the client.
func (b *BaseProvider) ResetPause() {
	if b.client != nil {
		b.client.ResetPause()
	}
}

// SnapshotProbePause is retained for compatibility; probes now run against
// the live client with a probe context that forbids state mutation, so no
// snapshot/restore (and its race with real traffic) is needed (F-38).
func (b *BaseProvider) SnapshotProbePause() func() {
	return func() {}
}

// HTTPClient exposes the shared client for state adoption.
func (b *BaseProvider) HTTPClient() *HTTPClient { return b.client }

// AdoptRuntimeStateFrom carries limiter/pause/failure/secret state from the
// previous instance of this provider into the rebuilt one (F-38).
func (b *BaseProvider) AdoptRuntimeStateFrom(old Provider, rateLimit float64) {
	if b.client == nil || old == nil {
		return
	}
	if oc, ok := old.(interface{ HTTPClient() *HTTPClient }); ok {
		b.client.adoptStateFrom(oc.HTTPClient(), rateLimit)
	}
}

// CloseIdleConnections releases non-shared transport idle connections.
func (b *BaseProvider) CloseIdleConnections() {
	if b.client != nil {
		b.client.CloseIdleConnections()
	}
}

// Enabled reports whether the provider is enabled and returns the canonical disabled reason otherwise.
func (b *BaseProvider) Enabled() (bool, string) {
	if !b.On {
		env := EnabledEnvVar(b.desc.ID)
		if b.desc.RiskLevel == RiskScraping {
			return false, fmt.Sprintf("scraping; enable with %s at your own risk", env)
		}
		return false, "disabled by " + env
	}
	return true, ""
}

// SetHTTPClient overrides the underlying *http.Client (intended for tests).
func (b *BaseProvider) SetHTTPClient(hc *http.Client) {
	if b.client != nil {
		b.client.SetHTTPClient(hc)
	}
}

func (b *BaseProvider) applyRuntime(rc RuntimeConfig) {
	if rc.RateLimit > 0 && b.client != nil {
		b.client.SetRateLimit(rc.RateLimit)
	}
	if rc.BaseURL != "" {
		b.Base = strings.TrimRight(rc.BaseURL, "/")
	}
}

// EnabledEnvVar returns the canonical enable/disable environment variable name for provider id.
func EnabledEnvVar(id string) string {
	return "BOOKROOM_" + strings.ToUpper(id) + "_ENABLED"
}

// ResolveBase resolves a custom base URL override from RuntimeConfig (envVar, then BaseURL), falling back to def.
func (rc RuntimeConfig) ResolveBase(envVar, def string) string {
	base := def
	if v := strings.TrimSpace(rc.GetEnv(envVar)); v != "" {
		base = v
	}
	if rc.BaseURL != "" {
		base = rc.BaseURL
	}
	return base
}

// RegisterSimple registers a standard toggleable provider constructed by newFn(enabled).
func RegisterSimple[P baseRuntimeTarget](desc Descriptor, newFn func(bool) P) {
	RegisterConfigured(desc, func(rc RuntimeConfig) (P, error) {
		return newFn(rc.ResolveEnabled(EnabledEnvVar(desc.ID), desc.DefaultEnabled)), nil
	})
}

// RegisterConfigured registers a provider constructed from RuntimeConfig and automatically
// applies RateLimit and BaseURL overrides.
func RegisterConfigured[P baseRuntimeTarget](desc Descriptor, build func(RuntimeConfig) (P, error)) {
	Register(desc, func(rc RuntimeConfig) (Provider, error) {
		p, err := build(rc)
		if err != nil {
			return nil, err
		}
		p.applyRuntime(rc)
		if rc.BaseURL != "" {
			if setter, ok := any(p).(baseURLSetter); ok {
				setter.SetBaseURL(strings.TrimRight(rc.BaseURL, "/"))
			}
		}
		return p, nil
	})
}
