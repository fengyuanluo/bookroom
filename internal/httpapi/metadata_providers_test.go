package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/auth"
	"bookroom/internal/config"
	"bookroom/internal/httpapi"
	"bookroom/internal/kosync"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/opds"
	"bookroom/internal/proxy"
	"bookroom/internal/readest"
	"bookroom/internal/scrape"
	_ "bookroom/internal/scrape/all"
	"bookroom/internal/stats"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

type richStubProvider struct {
	mu          sync.Mutex
	desc        scrape.Descriptor
	enabled     bool
	reason      string
	rateLimit   float64
	settings    map[string]string
	pausedReset atomic.Int32
	searchFn    func(context.Context, scrape.Query) ([]scrape.Candidate, error)
	getFn       func(context.Context, string) (scrape.Candidate, error)
}

func (p *richStubProvider) ID() string                    { return p.desc.ID }
func (p *richStubProvider) Name() string                  { return p.desc.Name }
func (p *richStubProvider) WorkType() model.WorkType      { return p.desc.WorkType }
func (p *richStubProvider) Descriptor() scrape.Descriptor { return p.desc }

func (p *richStubProvider) Enabled() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.enabled, p.reason
}

func (p *richStubProvider) Configure(rc scrape.RuntimeConfig) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.enabled = rc.ResolveEnabled("", p.desc.DefaultEnabled)
	if !p.enabled {
		p.reason = "disabled"
	} else {
		p.reason = ""
	}
	p.rateLimit = rc.Rate(p.desc.DefaultRateLimit)
	p.settings = rc.Settings
	return nil
}

func (p *richStubProvider) ResetPause() {
	p.pausedReset.Add(1)
}

func (p *richStubProvider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if p.searchFn != nil {
		return p.searchFn(ctx, q)
	}
	return nil, nil
}

func (p *richStubProvider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	if p.getFn != nil {
		return p.getFn(ctx, id)
	}
	return scrape.Candidate{}, scrape.ErrNotFound
}

func TestMetadataProvidersAdminLifecycleAndAuthz(t *testing.T) {
	const testSecretEnv = "BOOKROOM_TEST_RICH_SECRET"
	t.Setenv(testSecretEnv, "super-secret-token-value")

	alpha := &richStubProvider{
		desc: scrape.Descriptor{
			ID:               "alpha",
			Name:             "Alpha Source",
			Description:      "Primary published source",
			WorkType:         model.WorkTypePublished,
			WorkTypes:        []model.WorkType{model.WorkTypePublished},
			Languages:        []string{"en", "zh"},
			DefaultPriority:  10,
			DefaultEnabled:   true,
			DefaultRateLimit: 2.5,
			RequiresAuth:     false,
			RiskLevel:        scrape.RiskOfficial,
			Capabilities:     scrape.ProviderCapabilities{ISBN: true, TitleAuthor: true, Cover: true, Series: true},
			SourceProject:    "bookroom-test",
			DocsURL:          "https://example.invalid/docs/alpha",
			SampleQuery:      scrape.Query{Title: "Dune", Author: "Frank Herbert"},
			SettingsSchema: []scrape.SettingField{
				{Key: "contact", Label: "Contact Email", Type: "string", Description: "Polite UA contact", DefaultValue: "bot@example.invalid"},
				{Key: "mirror", Label: "Mirror Label", Type: "string"},
				{Key: "apiKey", Label: "API Key", Type: "string", Secret: true, EnvVar: testSecretEnv},
			},
		},
		enabled: true,
		searchFn: func(_ context.Context, q scrape.Query) ([]scrape.Candidate, error) {
			return []scrape.Candidate{{
				Provider:   "alpha",
				ProviderID: "a-1",
				Metadata:   library.Metadata{Title: q.Title, Authors: []string{"Frank Herbert"}, WorkType: model.WorkTypePublished},
			}}, nil
		},
	}

	beta := &richStubProvider{
		desc: scrape.Descriptor{
			ID:               "beta",
			Name:             "Beta Source",
			Description:      "Secondary published source",
			WorkType:         model.WorkTypePublished,
			WorkTypes:        []model.WorkType{model.WorkTypePublished},
			Languages:        []string{"en"},
			DefaultPriority:  20,
			DefaultEnabled:   true,
			DefaultRateLimit: 1.0,
			RiskLevel:        scrape.RiskCommunity,
			Capabilities:     scrape.ProviderCapabilities{ISBN: true, TitleAuthor: true},
		},
		enabled: true,
		searchFn: func(_ context.Context, q scrape.Query) ([]scrape.Candidate, error) {
			return []scrape.Candidate{{
				Provider:   "beta",
				ProviderID: "b-1",
				Metadata:   library.Metadata{Title: q.Title, Authors: []string{"Frank Herbert"}, WorkType: model.WorkTypePublished},
			}}, nil
		},
	}

	needAuth := &richStubProvider{
		desc: scrape.Descriptor{
			ID:               "needauth",
			Name:             "Needs Auth",
			WorkType:         model.WorkTypePublished,
			WorkTypes:        []model.WorkType{model.WorkTypePublished},
			DefaultPriority:  30,
			DefaultEnabled:   false,
			DefaultRateLimit: 1.0,
			RequiresAuth:     true,
			AuthEnvVars:      []string{"BOOKROOM_TEST_UNSET_PROVIDER_KEY"},
			RiskLevel:        scrape.RiskOfficial,
			SettingsSchema: []scrape.SettingField{
				{Key: "token", Label: "Token", Type: "string", Secret: true, EnvVar: "BOOKROOM_TEST_UNSET_PROVIDER_KEY"},
			},
		},
		enabled: false,
		reason:  "set BOOKROOM_TEST_UNSET_PROVIDER_KEY",
	}

	webnovelOnly := &richStubProvider{
		desc: scrape.Descriptor{
			ID:               "webonly",
			Name:             "Webnovel Only",
			WorkType:         model.WorkTypeWebnovel,
			WorkTypes:        []model.WorkType{model.WorkTypeWebnovel},
			DefaultPriority:  40,
			DefaultEnabled:   true,
			DefaultRateLimit: 2.0,
			RiskLevel:        scrape.RiskCommunity,
			Capabilities:     scrape.ProviderCapabilities{TitleAuthor: true, Webnovel: true},
		},
		enabled: true,
		searchFn: func(_ context.Context, q scrape.Query) ([]scrape.Candidate, error) {
			return []scrape.Candidate{{
				Provider:   "webonly",
				ProviderID: "wn-1",
				Metadata:   library.Metadata{Title: q.Title, Authors: []string{q.Author}, WorkType: model.WorkTypeWebnovel},
			}}, nil
		},
	}

	e := newEnv(t, envOptions{providers: []scrape.Provider{alpha, beta, needAuth, webnovelOnly}})
	_, readerToken := e.user("reader")

	// 1. AuthN (401) and AuthZ (403 for non-admin; GET list allowed for normal user).
	e.expect(e.call("GET", "/api/v1/metadata/providers", "", nil), 401, nil)
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", "", map[string]any{"providerIds": []string{"beta", "alpha"}}), 401, nil)
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", "", map[string]any{"enabled": false}), 401, nil)
	e.expect(e.call("DELETE", "/api/v1/metadata/providers/alpha/pause", "", nil), 401, nil)
	e.expect(e.call("POST", "/api/v1/metadata/providers/alpha/test", "", nil), 401, nil)

	e.expect(e.call("GET", "/api/v1/metadata/providers", readerToken, nil), 200, nil)
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", readerToken, map[string]any{"providerIds": []string{"beta", "alpha"}}), 403, nil)
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", readerToken, map[string]any{"enabled": false}), 403, nil)
	e.expect(e.call("DELETE", "/api/v1/metadata/providers/alpha/pause", readerToken, nil), 403, nil)
	e.expect(e.call("POST", "/api/v1/metadata/providers/alpha/test", readerToken, nil), 403, nil)

	// 2. GET /api/v1/metadata/providers exposes rich self-description fields & omits secrets.
	var list api.ProviderList
	e.expect(e.call("GET", "/api/v1/metadata/providers", e.admin, nil), 200, &list)
	require.Len(t, list.Items, 4)
	gotAlpha := list.Items[0]
	assert.Equal(t, "alpha", gotAlpha.Id)
	assert.Equal(t, "Primary published source", *gotAlpha.Description)
	assert.Equal(t, []api.WorkType{api.WorkTypePublished}, *gotAlpha.WorkTypes)
	assert.Equal(t, []string{"en", "zh"}, *gotAlpha.Languages)
	assert.Equal(t, 10, *gotAlpha.Priority)
	assert.Equal(t, 10, *gotAlpha.DefaultPriority)
	assert.True(t, *gotAlpha.DefaultEnabled)
	assert.Nil(t, gotAlpha.EnabledOverride)
	assert.False(t, *gotAlpha.RequiresAuth)
	assert.True(t, *gotAlpha.Configured)
	assert.Equal(t, 2.5, *gotAlpha.RateLimit)
	assert.Equal(t, 2.5, *gotAlpha.DefaultRateLimit)
	assert.Equal(t, api.Official, *gotAlpha.RiskLevel)
	require.NotNil(t, gotAlpha.Capabilities)
	assert.True(t, gotAlpha.Capabilities.Series)
	assert.Equal(t, "bookroom-test", *gotAlpha.SourceProject)
	assert.Equal(t, "https://example.invalid/docs/alpha", *gotAlpha.DocsUrl)
	require.NotNil(t, gotAlpha.SettingsSchema)
	require.Len(t, *gotAlpha.SettingsSchema, 3)

	// 3. PATCH validation errors (404 unknown, 400 invalid bounds/empty/secret write, 409 missing creds).
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/missing", e.admin, map[string]any{"enabled": false}), 404, nil)
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{}), 400, nil)
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{"priority": 0}), 400, nil)
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{"rateLimit": 0}), 400, nil)
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{"rateLimit": 55}), 400, nil)

	var secretErr api.Problem
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{
		"settings": map[string]any{"apiKey": "leaked-value"},
	}), 400, &secretErr)
	require.NotNil(t, secretErr.Detail)
	assert.Contains(t, *secretErr.Detail, testSecretEnv)

	e.expect(e.call("PATCH", "/api/v1/metadata/providers/needauth", e.admin, map[string]any{"enabled": true}), 409, nil)

	// 4. PATCH valid updates: enable/disable, priority, rateLimit, non-secret settings, single-key null & full null reset.
	var patched api.MetadataProvider
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{
		"enabled":   false,
		"priority":  50,
		"rateLimit": 5.5,
		"settings":  map[string]any{"contact": "admin@example.invalid", "mirror": "eu"},
	}), 200, &patched)
	assert.False(t, patched.Enabled)
	require.NotNil(t, patched.EnabledOverride)
	assert.False(t, *patched.EnabledOverride)
	assert.Equal(t, 50, *patched.Priority)
	assert.Equal(t, 5.5, *patched.RateLimit)
	require.NotNil(t, patched.Settings)
	assert.Equal(t, map[string]string{"contact": "admin@example.invalid", "mirror": "eu"}, *patched.Settings)

	// Delete a single key via null value while keeping other overrides intact.
	var patchedDel api.MetadataProvider
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{
		"settings": map[string]any{"mirror": nil},
	}), 200, &patchedDel)
	require.NotNil(t, patchedDel.Settings)
	assert.Equal(t, map[string]string{"contact": "admin@example.invalid"}, *patchedDel.Settings)
	assert.False(t, patchedDel.Enabled)
	assert.Equal(t, 50, *patchedDel.Priority)

	// Reset all overrides back to defaults using explicit JSON nulls.
	var reset api.MetadataProvider
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/alpha", e.admin, map[string]any{
		"enabled":   nil,
		"priority":  nil,
		"rateLimit": nil,
		"settings":  nil,
	}), 200, &reset)
	assert.True(t, reset.Enabled)
	assert.Nil(t, reset.EnabledOverride)
	assert.Equal(t, 10, *reset.Priority)
	assert.Equal(t, 2.5, *reset.RateLimit)
	require.NotNil(t, reset.Settings)
	assert.Empty(t, *reset.Settings)

	// 5. PUT /api/v1/metadata/providers/order reorders priorities and affects Search tie-breaking;
	// also verifies static /order does not collide with /{providerId} in Gin.
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", e.admin, map[string]any{"providerIds": []string{}}), 400, nil)
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", e.admin, map[string]any{"providerIds": []string{"alpha", "alpha"}}), 400, nil)
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", e.admin, map[string]any{"providerIds": []string{"unknown"}}), 400, nil)

	var reordered api.ProviderList
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", e.admin, map[string]any{
		"providerIds": []string{"beta", "alpha"},
	}), 200, &reordered)
	require.GreaterOrEqual(t, len(reordered.Items), 2)
	assert.Equal(t, "beta", reordered.Items[0].Id)
	assert.Equal(t, 10, *reordered.Items[0].Priority)
	assert.Equal(t, "alpha", reordered.Items[1].Id)
	assert.Equal(t, 20, *reordered.Items[1].Priority)

	// Upload a book and search: beta should rank ahead of alpha on identical scores.
	epPath := testutil.WriteEPUB(t, t.TempDir(), "dune.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	var bk book
	e.expect(e.upload(e.admin, epPath), 201, &bk)

	var cands api.CandidateList
	e.expect(e.call("POST", "/api/v1/books/"+bk.Hash+"/metadata/search", e.admin, map[string]any{}), 200, &cands)
	require.GreaterOrEqual(t, len(cands.Candidates), 2)
	assert.Equal(t, "beta", cands.Candidates[0].Provider)
	assert.Equal(t, "alpha", cands.Candidates[1].Provider)

	// MetadataQuery.workType passthrough routes directly to webnovel-only provider.
	var wnCands api.CandidateList
	e.expect(e.call("POST", "/api/v1/books/"+bk.Hash+"/metadata/search", e.admin, map[string]any{
		"workType": "webnovel",
		"title":    "凡人修仙传",
		"author":   "忘语",
	}), 200, &wnCands)
	require.Len(t, wnCands.Candidates, 1)
	assert.Equal(t, "webonly", wnCands.Candidates[0].Provider)
}

func TestMetadataProviderPauseClearAndTestProbes(t *testing.T) {
	coverBytes := append(testutil.PNG(t), make([]byte, 1200)...)
	coverSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok-cover.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(coverBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer coverSrv.Close()

	var mode atomic.Int32 // 0=ok, 1=empty, 2=auth_failed, 3=rate_limited, 4=antibot
	const (
		modeOK = iota
		modeEmpty
		modeAuthFailed
		modeRateLimited
		modeAntiBot
	)

	probeProv := &richStubProvider{
		desc: scrape.Descriptor{
			ID:               "probeprov",
			Name:             "Probe Provider",
			WorkType:         model.WorkTypePublished,
			WorkTypes:        []model.WorkType{model.WorkTypePublished},
			DefaultPriority:  10,
			DefaultEnabled:   true,
			DefaultRateLimit: 5,
			RiskLevel:        scrape.RiskOfficial,
			Capabilities:     scrape.ProviderCapabilities{ISBN: true, TitleAuthor: true, Cover: true},
			SampleQuery:      scrape.Query{Title: "Dune", Author: "Frank Herbert"},
		},
		enabled: true,
		searchFn: func(_ context.Context, q scrape.Query) ([]scrape.Candidate, error) {
			switch mode.Load() {
			case modeOK:
				return []scrape.Candidate{{
					Provider:   "probeprov",
					ProviderID: "rec-1",
					CoverURL:   coverSrv.URL + "/ok-cover.png",
					Metadata:   library.Metadata{Title: q.Title, Authors: []string{q.Author}, WorkType: model.WorkTypePublished},
				}}, nil
			case modeEmpty:
				return nil, nil
			case modeAuthFailed:
				return nil, &scrape.AuthError{Provider: "probeprov", StatusCode: 401, Message: "invalid token"}
			case modeRateLimited:
				return nil, &scrape.PauseError{Provider: "probeprov", StatusCode: 429, RetryAt: time.Now().Add(15 * time.Minute), Reason: "HTTP 429"}
			case modeAntiBot:
				return nil, &scrape.AntiBotError{Provider: "probeprov", StatusCode: 403, Reason: "captcha challenge"}
			default:
				return nil, nil
			}
		},
		getFn: func(_ context.Context, id string) (scrape.Candidate, error) {
			return scrape.Candidate{
				Provider:   "probeprov",
				ProviderID: id,
				CoverURL:   coverSrv.URL + "/ok-cover.png",
				Metadata: library.Metadata{
					Title:       "Dune",
					Authors:     []string{"Frank Herbert"},
					Description: "Arrakis.",
					WorkType:    model.WorkTypePublished,
				},
			}, nil
		},
	}

	unconfiguredProv := &richStubProvider{
		desc: scrape.Descriptor{
			ID:           "unconfigured",
			Name:         "Unconfigured",
			WorkType:     model.WorkTypePublished,
			RequiresAuth: true,
			AuthEnvVars:  []string{"BOOKROOM_TEST_MISSING_TOKEN"},
			RiskLevel:    scrape.RiskOfficial,
		},
		enabled: false,
	}

	disabledProv := &richStubProvider{
		desc: scrape.Descriptor{
			ID:             "disabledprov",
			Name:           "Disabled Provider",
			WorkType:       model.WorkTypePublished,
			DefaultEnabled: false,
			RiskLevel:      scrape.RiskScraping,
		},
		enabled: false,
		reason:  "disabled by default",
	}

	e := newEnv(t, envOptions{providers: []scrape.Provider{probeProv, unconfiguredProv, disabledProv}})
	e.scrape.SetCoverHTTPClient(coverSrv.Client())

	// 1. Unknown provider returns 404 on DELETE /pause and POST /test.
	e.expect(e.call("DELETE", "/api/v1/metadata/providers/missing/pause", e.admin, nil), 404, nil)
	e.expect(e.call("POST", "/api/v1/metadata/providers/missing/test", e.admin, nil), 404, nil)

	// 2. Healthy probe with default SampleQuery (empty body) + cover probe.
	var res api.TestMetadataProviderResponse
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, map[string]any{
		"fetchDetail": true,
		"probeCover":  true,
	}), 200, &res)
	assert.True(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryOk, res.Diagnosis.Category)
	assert.Equal(t, 1, res.CandidateCount)
	require.NotNil(t, res.TopCandidate)
	assert.Equal(t, "Arrakis.", *res.TopCandidate.Description)
	require.NotNil(t, res.CoverProbe)
	assert.True(t, res.CoverProbe.Ok)
	assert.Equal(t, 200, *res.CoverProbe.Status)

	// Empty body (nil requestBody) falls back to SampleQuery cleanly.
	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, nil), 200, &res)
	assert.True(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryOk, res.Diagnosis.Category)

	// Invalid ISBN returns 400.
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, map[string]any{"isbn": "not-an-isbn"}), 400, nil)

	// 3. Diagnosis categories: no_results, missing_credentials, disabled, auth_failed, rate_limited, antibot_challenge.
	mode.Store(modeEmpty)
	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, map[string]any{}), 200, &res)
	assert.False(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryNoResults, res.Diagnosis.Category)

	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/unconfigured/test", e.admin, nil), 200, &res)
	assert.False(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryMissingCredentials, res.Diagnosis.Category)

	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/disabledprov/test", e.admin, nil), 200, &res)
	assert.False(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryDisabled, res.Diagnosis.Category)

	mode.Store(modeAuthFailed)
	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, nil), 200, &res)
	assert.False(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryAuthFailed, res.Diagnosis.Category)
	require.NotNil(t, res.Diagnosis.HttpStatus)
	assert.Equal(t, 401, *res.Diagnosis.HttpStatus)

	mode.Store(modeAntiBot)
	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, nil), 200, &res)
	assert.False(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryAntibotChallenge, res.Diagnosis.Category)
	require.NotNil(t, res.Diagnosis.HttpStatus)
	assert.Equal(t, 403, *res.Diagnosis.HttpStatus)

	// Probe encountering 429 must report rate_limited WITHOUT persisting pause state.
	mode.Store(modeRateLimited)
	res = api.TestMetadataProviderResponse{}
	e.expect(e.call("POST", "/api/v1/metadata/providers/probeprov/test", e.admin, nil), 200, &res)
	assert.False(t, res.Ok)
	assert.Equal(t, api.ProviderDiagnosisCategoryRateLimited, res.Diagnosis.Category)
	require.NotNil(t, res.Diagnosis.HttpStatus)
	assert.Equal(t, 429, *res.Diagnosis.HttpStatus)

	var plist api.ProviderList
	e.expect(e.call("GET", "/api/v1/metadata/providers", e.admin, nil), 200, &plist)
	assert.Nil(t, plist.Items[0].PausedUntil, "POST /test probe must not mutate persisted pause state")

	// 4. Trigger real pause via Search, then clear cooldown via DELETE /pause.
	epPath := testutil.WriteEPUB(t, t.TempDir(), "probe.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert"})
	var bk book
	e.expect(e.upload(e.admin, epPath), 201, &bk)

	var cands api.CandidateList
	e.expect(e.call("POST", "/api/v1/books/"+bk.Hash+"/metadata/search", e.admin, map[string]any{"provider": "probeprov"}), 200, &cands)
	require.Len(t, cands.Errors, 1)

	e.expect(e.call("GET", "/api/v1/metadata/providers", e.admin, nil), 200, &plist)
	require.NotNil(t, plist.Items[0].PausedUntil)

	var cleared api.MetadataProvider
	e.expect(e.call("DELETE", "/api/v1/metadata/providers/probeprov/pause", e.admin, nil), 200, &cleared)
	assert.Nil(t, cleared.PausedUntil)
	assert.GreaterOrEqual(t, probeProv.pausedReset.Load(), int32(1))

	// After clearing pause, search hits provider immediately again.
	mode.Store(modeOK)
	e.expect(e.call("POST", "/api/v1/books/"+bk.Hash+"/metadata/search", e.admin, map[string]any{"provider": "probeprov"}), 200, &cands)
	assert.Empty(t, cands.Errors)
	require.Len(t, cands.Candidates, 1)
}

func TestMetadataProvidersSecurityHardening(t *testing.T) {
	useFastHashParams(t)
	ctx := context.Background()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir: dir, JWTSecret: strings.Repeat("s", 40),
		AccessTTL: time.Hour, RefreshTTL: time.Hour,
		MaxUpload: 64 << 20, CORSOrigins: []string{"*"}, ScrapeAuto: true,
	}
	st, err := store.Open(ctx, filepath.Join(dir, "sec.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, cfg.MaxUpload, true)
	require.NoError(t, err)
	storage, err := readest.NewStorage(st, lib, dir, cfg.JWTSecret)
	require.NoError(t, err)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sc, err := scrape.BuildFromRegistry(st, lib, time.Millisecond, log, cfg)
	require.NoError(t, err)

	deps := httpapi.Deps{
		Cfg: cfg, Store: st, Auth: auth.New(st, cfg.JWTSecret, cfg.AccessTTL, cfg.RefreshTTL, nil), Lib: lib,
		Sync: readest.NewSync(st), Storage: storage, Replicas: readest.NewReplicas(st),
		Vocabulary: readest.NewVocabulary(st), Kosync: kosync.New(st),
		OPDS: &opds.Catalog{Lib: lib}, Stats: stats.New(st), Scrape: sc, Proxy: proxy.New(false, nil), Log: log, Version: "test",
	}
	defer deps.Auth.Close()

	srv, err := httpapi.New(deps)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	_, err = deps.Auth.CreateUser(ctx, "admin", "adminpass", "admin@example.com", true)
	require.NoError(t, err)
	e := &env{t: t, srv: ts, dataDir: dir, deps: deps, scrape: sc}
	e.admin = e.login("admin", "adminpass")

	// 1. Malicious wikisource language (SSRF authority injection) returns 400; valid language succeeds.
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/wikisource", e.admin, map[string]any{
		"settings": map[string]any{"language": "x@169.254.169.254/?"},
	}), 400, nil)
	var wsUpdated api.MetadataProvider
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/wikisource", e.admin, map[string]any{
		"settings": map[string]any{"language": "en"},
	}), 200, &wsUpdated)
	assert.Equal(t, "en", (*wsUpdated.Settings)["language"])

	// 2. Runtime baseUrl injection on weread (and other env-only baseUrl providers) is rejected with 400.
	for _, pid := range []string{"weread", "xiaoshuohub", "bangumi", "ranobedb", "openbd", "ndl"} {
		e.expect(e.call("PATCH", "/api/v1/metadata/providers/"+pid, e.admin, map[string]any{
			"settings": map[string]any{"baseUrl": "http://169.254.169.254/latest"},
		}), 400, nil)
	}

	// 3. Invalid applebooks country returns 400.
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/applebooks", e.admin, map[string]any{
		"settings": map[string]any{"country": "US1"},
	}), 400, nil)

	// 4. Setting value exceeding 512 chars returns 400 via OpenAPI validator & service guard.
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/openlibrary", e.admin, map[string]any{
		"settings": map[string]any{"contact": strings.Repeat("a", 513)},
	}), 400, nil)

	// 5. Unknown top-level fields rejected by additionalProperties: false.
	e.expect(e.call("PATCH", "/api/v1/metadata/providers/openlibrary", e.admin, map[string]any{
		"enabled":      true,
		"extraUnknown": 123,
	}), 400, nil)
	e.expect(e.call("PUT", "/api/v1/metadata/providers/order", e.admin, map[string]any{
		"providerIds":  []string{"openlibrary"},
		"extraUnknown": true,
	}), 400, nil)
}
