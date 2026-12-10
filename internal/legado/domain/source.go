package domain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

var (
	ErrMissingBookSourceURL  = errors.New("bookSourceUrl is required")
	ErrMissingBookSourceName = errors.New("bookSourceName is required")
	ErrNotFound              = errors.New("book source not found")
	ErrConflict              = errors.New("book source conflicts with an existing source")
)

// DefaultRespondTime matches Legado's default source response time in milliseconds.
const DefaultRespondTime int64 = 180000

const (
	VariableNameSourceVariable = "sourceVariable"
	VariableNameLoginHeader    = "loginHeader"
	VariableNameLoginInfo      = "loginInfo"
	VariableNameExploreInfoMap = "exploreInfoMap"
	VariableNameUserPrefix     = "v_"
)

// BookSource represents a Legado 3.x / Sigma / MD3 compatible book source definition.
type BookSource struct {
	SourceID          string                 `json:"sourceId,omitempty"`
	BookSourceURL     string                 `json:"bookSourceUrl"`
	BookSourceName    string                 `json:"bookSourceName"`
	BookSourceGroup   string                 `json:"bookSourceGroup,omitempty"`
	BookSourceType    int                    `json:"bookSourceType"`
	BookURLPattern    string                 `json:"bookUrlPattern,omitempty"`
	CustomOrder       int                    `json:"customOrder"`
	Enabled           bool                   `json:"enabled"`
	EnabledExplore    bool                   `json:"enabledExplore"`
	EventListener     bool                   `json:"eventListener,omitempty"`
	CustomButton      bool                   `json:"customButton,omitempty"`
	HomepageModules   json.RawMessage        `json:"homepageModules,omitempty"`
	ThemeAware        json.RawMessage        `json:"themeAware,omitempty"`
	RelatedBooks      json.RawMessage        `json:"relatedBooks,omitempty"`
	JSLib             string                 `json:"jsLib,omitempty"`
	EnabledCookieJar  bool                   `json:"enabledCookieJar"`
	ConcurrentRate    string                 `json:"concurrentRate,omitempty"`
	Header            string                 `json:"header,omitempty"`
	LoginURL          string                 `json:"loginUrl,omitempty"`
	LoginUI           string                 `json:"loginUi,omitempty"`
	LoginCheckJS      string                 `json:"loginCheckJs,omitempty"`
	CoverDecodeJS     string                 `json:"coverDecodeJs,omitempty"`
	BookSourceComment string                 `json:"bookSourceComment,omitempty"`
	VariableComment   string                 `json:"variableComment,omitempty"`
	LastUpdateTime    int64                  `json:"lastUpdateTime"`
	RespondTime       int64                  `json:"respondTime"`
	Weight            int                    `json:"weight"`
	ExploreURL        string                 `json:"exploreUrl,omitempty"`
	ExploreScreen     string                 `json:"exploreScreen,omitempty"`
	RuleExplore       Flexible[ExploreRule]  `json:"ruleExplore,omitempty"`
	SearchURL         string                 `json:"searchUrl,omitempty"`
	RuleSearch        Flexible[SearchRule]   `json:"ruleSearch,omitempty"`
	RuleBookInfo      Flexible[BookInfoRule] `json:"ruleBookInfo,omitempty"`
	RuleToc           Flexible[TocRule]      `json:"ruleToc,omitempty"`
	RuleContent       Flexible[ContentRule]  `json:"ruleContent,omitempty"`
	RuleReview        json.RawMessage        `json:"ruleReview,omitempty"`
	RawJSON           json.RawMessage        `json:"-"`
}

// Validate checks mandatory source identity fields.
func (s *BookSource) Validate() error {
	if strings.TrimSpace(s.BookSourceURL) == "" {
		return ErrMissingBookSourceURL
	}
	if strings.TrimSpace(s.BookSourceName) == "" {
		return ErrMissingBookSourceName
	}
	return nil
}

// Normalize validates and fills deterministic sourceId and default respondTime.
func (s *BookSource) Normalize() error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s.SourceID == "" {
		s.SourceID = SourceIDFromURL(s.BookSourceURL)
	}
	if s.RespondTime <= 0 {
		s.RespondTime = DefaultRespondTime
	}
	return nil
}

// UnmarshalJSON parses a BookSource and applies Legado defaults for omitted/null fields.
func (s *BookSource) UnmarshalJSON(data []byte) error {
	type plain BookSource
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*s = BookSource(decoded)
	return s.ApplyLegadoDefaults(data)
}

// ApplyLegadoDefaults applies Legado defaults when fields are absent or explicitly null.
func (s *BookSource) ApplyLegadoDefaults(data []byte) error {
	present := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &present); err != nil {
		return err
	}
	applyBool := func(name string, target *bool, fallback bool) {
		raw, ok := present[name]
		if !ok || string(bytes.TrimSpace(raw)) == "null" {
			*target = fallback
			return
		}
		var value bool
		if err := json.Unmarshal(raw, &value); err == nil {
			*target = value
		}
	}
	applyBool("enabled", &s.Enabled, true)
	applyBool("enabledExplore", &s.EnabledExplore, true)
	applyBool("enabledCookieJar", &s.EnabledCookieJar, true)
	if raw, ok := present["respondTime"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		var value int64
		if err := json.Unmarshal(raw, &value); err == nil {
			s.RespondTime = value
		}
	} else {
		s.RespondTime = DefaultRespondTime
	}
	return nil
}

// SourceIDFromURL derives a deterministic opaque source ID from bookSourceUrl.
func SourceIDFromURL(bookSourceURL string) string {
	sum := sha256.Sum256([]byte(bookSourceURL))
	return "src_" + hex.EncodeToString(sum[:])[:24]
}

// ParseBookSource unmarshals, preserves RawJSON, normalizes, and applies Legado defaults.
func ParseBookSource(data []byte) (*BookSource, error) {
	var source BookSource
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, err
	}
	source.RawJSON = append(source.RawJSON[:0], data...)
	if err := source.Normalize(); err != nil {
		return nil, err
	}
	if err := source.ApplyLegadoDefaults(data); err != nil {
		return nil, err
	}
	return &source, nil
}

// Page wraps paged repository query results.
type Page[T any] struct {
	Items      []T
	Total      int
	NextCursor string
}

// BookSourceFilter filters listed or streamed book sources.
type BookSourceFilter struct {
	Keyword        string
	Group          string
	Enabled        *bool
	EnabledExplore *bool
	Page           int
	PageSize       int
	Cursor         string
	Limit          int
	SummaryOnly    bool
}

// SourceOrder specifies a customOrder update for a source.
type SourceOrder struct {
	SourceID    string
	CustomOrder int
}

// BookSourceRepository persists and queries Legado book sources.
type BookSourceRepository interface {
	Save(ctx context.Context, source *BookSource) error
	SaveMany(ctx context.Context, sources []*BookSource) error
	FindByID(ctx context.Context, id string) (*BookSource, error)
	FindByURL(ctx context.Context, url string) (*BookSource, error)
	List(ctx context.Context, filter BookSourceFilter) (Page[*BookSource], error)
	StreamAll(ctx context.Context, filter BookSourceFilter, yield func(*BookSource) error) error
	StreamSearchSources(ctx context.Context, yield func(*BookSource) error) error
	Count(ctx context.Context, filter BookSourceFilter) (int, error)
	Delete(ctx context.Context, id string) error
	UpdateEnabled(ctx context.Context, id string, enabled bool) error
	UpdateExploreEnabled(ctx context.Context, id string, enabled bool) error
	Reorder(ctx context.Context, orders []SourceOrder) error
}

// VariableRepository persists encrypted per-source script variables.
type VariableRepository interface {
	GetVariable(ctx context.Context, sourceURL string, name string) (value string, ok bool, err error)
	PutVariable(ctx context.Context, sourceURL string, name string, value string) error
	DeleteVariable(ctx context.Context, sourceURL string, name string) error
}

// SplitGroups splits group/scope strings by English/Chinese commas and semicolons.
func SplitGroups(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；'
	})
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		group := strings.TrimSpace(field)
		if group == "" {
			continue
		}
		if _, ok := seen[group]; ok {
			continue
		}
		seen[group] = struct{}{}
		out = append(out, group)
	}
	return out
}
