// Package xiaoshuohub implements the xiaoshuohub Chinese web novel metadata provider.
package xiaoshuohub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

const (
	defaultBase = "https://api.xiaoshuohub.com"
	// xshLowWater pauses the source before the server starts answering 429.
	xshLowWater = 20
)

var descriptor = scrape.Descriptor{
	ID:               "xiaoshuohub",
	Name:             "小说汇 xiaoshuohub",
	Description:      "Chinese web novel metadata API (200 req/day anonymous, 1000 req/day with app credentials)",
	WorkType:         model.WorkTypeWebnovel,
	WorkTypes:        []model.WorkType{model.WorkTypeWebnovel},
	Languages:        []string{"zh"},
	DefaultPriority:  100,
	DefaultEnabled:   true,
	DefaultRateLimit: 2,
	RequiresAuth:     false,
	AuthEnvVars:      []string{"BOOKROOM_XIAOSHUOHUB_APP_KEY", "BOOKROOM_XIAOSHUOHUB_APP_SECRET"},
	RiskLevel:        scrape.RiskOfficial,
	Capabilities: scrape.ProviderCapabilities{
		TitleAuthor: true,
		Cover:       true,
		Webnovel:    true,
	},
	SourceProject: "xiaoshuohub",
	DocsURL:       "https://api.xiaoshuohub.com",
	SettingsSchema: []scrape.SettingField{
		{
			Key:         "appKey",
			Label:       "App Key",
			Type:        "string",
			Description: "Optional OAuth2 client key",
			Secret:      true,
			EnvVar:      "BOOKROOM_XIAOSHUOHUB_APP_KEY",
		},
		{
			Key:         "appSecret",
			Label:       "App Secret",
			Type:        "string",
			Description: "Optional OAuth2 client secret",
			Secret:      true,
			EnvVar:      "BOOKROOM_XIAOSHUOHUB_APP_SECRET",
		},
	},
	SampleQuery: scrape.Query{
		Title:  "凡人修仙传",
		Author: "忘语",
	},
}

func init() {
	scrape.RegisterConfigured(descriptor, func(rc scrape.RuntimeConfig) (*Provider, error) {
		return New(
			rc.ResolveEnabled(scrape.EnabledEnvVar(descriptor.ID), descriptor.DefaultEnabled),
			rc.ResolveBase("BOOKROOM_XIAOSHUOHUB_URL", defaultBase),
			rc.GetEnv("BOOKROOM_XIAOSHUOHUB_APP_KEY"),
			rc.GetEnv("BOOKROOM_XIAOSHUOHUB_APP_SECRET"),
		), nil
	})
}

// Provider queries the xiaoshuohub developer API (web novels only: no ISBN). Without app credentials it
// runs anonymously (200 calls/day per IP); with them 1000 calls per rolling 24 h.
type Provider struct {
	scrape.BaseProvider
	Key    string
	Secret string
	c      *scrape.HTTPClient

	mu      sync.Mutex
	token   string
	expires time.Time
	sf      singleflight.Group
}

// New constructs a xiaoshuohub provider.
func New(enabled bool, base, key, secret string) *Provider {
	p := &Provider{Key: key, Secret: secret}
	p.BaseProvider, p.c = scrape.NewBase(descriptor, enabled, base, "", key, secret)
	p.c.SetQuotaFunc(func(r *http.Response) time.Time {
		if rem, err := strconv.Atoi(r.Header.Get("Ratelimit-Remaining")); err == nil && rem < xshLowWater {
			// The window rolls over 24 h; an hour later enough calls have aged out to continue slowly.
			return time.Now().Add(time.Hour)
		}
		return time.Time{}
	})
	return p
}

// AdoptRuntimeStateFrom carries HTTP client state plus the OAuth token
// across a factory rebuild when credentials and base are unchanged (F-38).
func (x *Provider) AdoptRuntimeStateFrom(old scrape.Provider, rateLimit float64) {
	x.BaseProvider.AdoptRuntimeStateFrom(old, rateLimit)
	if o, ok := old.(*Provider); ok && o.Key == x.Key && o.Secret == x.Secret && o.Base == x.Base {
		o.mu.Lock()
		token, expires := o.token, o.expires
		o.mu.Unlock()
		x.mu.Lock()
		x.token, x.expires = token, expires
		x.mu.Unlock()
	}
}

func (x *Provider) Enabled() (bool, string) {
	if ok, reason := x.BaseProvider.Enabled(); !ok {
		return ok, reason
	}
	if x.Base == "" {
		return false, "set BOOKROOM_XIAOSHUOHUB_URL"
	}
	return true, ""
}

func (x *Provider) header(ctx context.Context) (http.Header, error) {
	h := http.Header{}
	if x.Key == "" {
		return h, nil
	}
	if tok := x.currentTokenIfFresh(); tok != "" {
		h.Set("Authorization", "Bearer "+tok)
		return h, nil
	}

	// DoChan + detached leader (F-38/F-41): waiters respect their own ctx
	// and a leader cancellation does not fail every waiter.
	ch := x.sf.DoChan("oauth-token", func() (any, error) {
		if tok := x.currentTokenIfFresh(); tok != "" {
			return tok, nil
		}
		leaderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		req, err := http.NewRequest(http.MethodPost, x.Base+"/authorization/token", strings.NewReader("grant_type=client_credentials"))
		if err != nil {
			return "", err
		}
		req.SetBasicAuth(x.Key, x.Secret)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		var tok struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int    `json:"expires_in"`
		}
		if err := x.c.DecodeJSON(leaderCtx, req, &tok); err != nil {
			return "", err
		}
		if tok.AccessToken == "" {
			return "", fmt.Errorf("xiaoshuohub: empty access_token in response")
		}
		x.c.AddSecret(tok.AccessToken)
		// Refresh an hour early (tokens live 48 h).
		exp := time.Now().Add(time.Duration(max(tok.ExpiresIn-3600, 60)) * time.Second)
		x.mu.Lock()
		x.token = tok.AccessToken
		x.expires = exp
		x.mu.Unlock()
		return tok.AccessToken, nil
	})
	var v any
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		v = res.Val
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	tok, _ := v.(string)
	if tok == "" {
		return nil, fmt.Errorf("xiaoshuohub: empty access_token in response")
	}
	h.Set("Authorization", "Bearer "+tok)
	return h, nil
}

func (x *Provider) currentTokenIfFresh() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.token != "" && time.Now().Before(x.expires) {
		return x.token
	}
	return ""
}

func (x *Provider) currentToken() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.token
}

func (x *Provider) getJSON(ctx context.Context, rawURL string, hdr http.Header, v any) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return scrape.RedactError(err, x.Key, x.Secret, x.currentToken())
	}
	for k, vs := range hdr {
		req.Header[k] = append([]string(nil), vs...)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	resp, err := x.c.Do(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if rem, err := strconv.Atoi(resp.Header.Get("Ratelimit-Remaining")); err == nil && rem < xshLowWater {
		return &scrape.PauseError{
			Provider:   descriptor.ID,
			RetryAt:    time.Now().Add(time.Hour),
			Reason:     fmt.Sprintf("rate-limit low-water mark reached (remaining=%d)", rem),
			StatusCode: http.StatusTooManyRequests,
		}
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, scrape.MaxBodyBytes)).Decode(v); err != nil {
		return fmt.Errorf("%s: decode: %w", descriptor.ID, scrape.RedactError(err, x.Key, x.Secret, x.currentToken()))
	}
	return nil
}

type xshWork struct {
	ID            int64    `json:"id"`
	Title         string   `json:"title"`
	TitleHTML     string   `json:"title_html"`
	Author        string   `json:"author"`
	Intro         string   `json:"intro"`
	IntroHTML     string   `json:"intro_html"`
	Cover         string   `json:"cover"`
	Status        string   `json:"status"`
	WordCount     *int64   `json:"word_count"`
	ChapterCount  *int     `json:"chapter_count"`
	LatestChapter string   `json:"latest_chapter"`
	LatestUpdate  string   `json:"latest_update"`
	Tags          []string `json:"tags"`
	Category      any      `json:"category"`
	Genre         *struct {
		Name string `json:"name"`
	} `json:"genre"`
}

func (w *xshWork) candidate() scrape.Candidate {
	c := scrape.Candidate{
		Provider:   descriptor.ID,
		ProviderID: strconv.FormatInt(w.ID, 10),
		SourceURL:  fmt.Sprintf("https://www.xiaoshuohub.com/book/%d/", w.ID),
		CoverURL:   w.Cover,
	}
	c.Title = w.Title
	if c.Title == "" {
		c.Title = model.StripHTML(w.TitleHTML)
	}
	c.Description = w.Intro
	if c.Description == "" {
		c.Description = model.StripHTML(w.IntroHTML)
	}
	if w.Author != "" {
		c.Authors = []string{w.Author}
	}
	c.Language = "zh"

	var rawTags []string
	rawTags = append(rawTags, w.Tags...)
	if w.Genre != nil && w.Genre.Name != "" {
		rawTags = append(rawTags, w.Genre.Name)
	}
	switch cat := w.Category.(type) {
	case string:
		rawTags = append(rawTags, cat)
	case map[string]any:
		if names, ok := cat["names"].([]any); ok {
			for _, n := range names {
				if s, ok := n.(string); ok {
					rawTags = append(rawTags, s)
				}
			}
		}
	}
	c.Tags = scrape.DedupStrings(rawTags)

	isPublished := false
	if w.WordCount == nil && w.ChapterCount == nil {
		for _, t := range c.Tags {
			if strings.Contains(t, "出版") {
				isPublished = true
				break
			}
		}
	}
	if isPublished {
		c.WorkType = model.WorkTypePublished
		return c
	}

	c.WorkType = model.WorkTypeWebnovel
	info := &model.WebnovelInfo{SourceUrl: new(c.SourceURL)}
	if w.WordCount != nil && *w.WordCount > 0 {
		info.WordCount = new(*w.WordCount)
	}
	if w.ChapterCount != nil && *w.ChapterCount > 0 {
		info.ChapterCount = new(*w.ChapterCount)
	}
	if w.Status == "ongoing" || w.Status == "completed" {
		info.Status = new(model.WebnovelInfoStatus(w.Status))
	}
	if w.LatestChapter != "" {
		info.LatestChapter = new(w.LatestChapter)
	}
	if w.LatestUpdate != "" {
		info.LatestUpdate = new(w.LatestUpdate)
	}
	c.Webnovel = info
	return c
}

func (x *Provider) Search(ctx context.Context, q scrape.Query) ([]scrape.Candidate, error) {
	if q.Title == "" {
		return nil, nil
	}
	h, err := x.header(ctx)
	if err != nil {
		return nil, err
	}
	params := url.Values{"q": {q.Title}}
	if q.Author != "" {
		params.Set("author", q.Author)
	}
	var res struct {
		Items []xshWork `json:"items"`
	}
	if err := x.getJSON(ctx, x.Base+"/v1/search?"+params.Encode(), h, &res); err != nil {
		return nil, err
	}
	out := make([]scrape.Candidate, 0, len(res.Items))
	for i := range res.Items {
		out = append(out, res.Items[i].candidate())
	}
	return out, nil
}

func (x *Provider) Get(ctx context.Context, id string) (scrape.Candidate, error) {
	id = strings.TrimSpace(id)
	safeID, err := scrape.SafePathSegment(id)
	if err != nil {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || id != strconv.FormatInt(n, 10) {
		return scrape.Candidate{}, scrape.ErrNotFound
	}
	h, err := x.header(ctx)
	if err != nil {
		return scrape.Candidate{}, err
	}
	var w xshWork
	if err := x.getJSON(ctx, x.Base+"/v1/works/"+safeID, h, &w); err != nil {
		return scrape.Candidate{}, err
	}
	return w.candidate(), nil
}
