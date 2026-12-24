// Package legado implements BookRoom-Server's book-source engine compatible with
// LegadoTeam/legado, HapeLee/legado-with-MD3, and Luoyacheng/legado-E (bookSourceType 0, 1, 3 + mainJs).
package legado

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

const (
	SourceTypeText  = 0
	SourceTypeAudio = 1
	SourceTypeImage = 2
	SourceTypeFile  = 3
)

// ErrUnsupportedBrowser is returned (HTTP 422) when a source demands WebView / headless browser execution.
var ErrUnsupportedBrowser = errors.New("unsupported_browser_capability")

// ErrEmptyChapterContent is returned when a chapter page succeeds at HTTP level but resolves to empty text.
var ErrEmptyChapterContent = errors.New("chapter_empty")

// UpstreamProblem carries a structured RFC 9457 error propagated from a trusted BookRoom-Search source.
type UpstreamProblem struct {
	Status      int    `json:"status"`
	Code        string `json:"code"`
	Detail      string `json:"detail"`
	Remediation string `json:"remediation,omitempty"`
	Channel     string `json:"channel,omitempty"`
	RetryAfter  int    `json:"retryAfter,omitempty"`
}

func (e *UpstreamProblem) Error() string {
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

// FlexChildStyle matches upstream Legado FlexChildStyle.kt.
type FlexChildStyle struct {
	LayoutFlexGrow         float64 `json:"layout_flexGrow,omitempty"`
	LayoutFlexShrink       float64 `json:"layout_flexShrink,omitempty"`
	LayoutAlignSelf        string  `json:"layout_alignSelf,omitempty"`
	LayoutFlexBasisPercent float64 `json:"layout_flexBasisPercent,omitempty"`
	LayoutWrapBefore       bool    `json:"layout_wrapBefore,omitempty"`
}

// ExploreKind strictly matches upstream Legado ExploreKind.kt (5 standard types: url/text/button/toggle/select).
type ExploreKind struct {
	Title    string          `json:"title"`
	URL      string          `json:"url,omitempty"`
	Type     string          `json:"type,omitempty"`
	Action   string          `json:"action,omitempty"`
	Chars    []string        `json:"chars,omitempty"`
	Default  string          `json:"default,omitempty"`
	ViewName string          `json:"viewName,omitempty"`
	Style    *FlexChildStyle `json:"style,omitempty"`
}

// RowUI mirrors upstream Legado RowUi.kt for dynamic loginUi forms.
type RowUI struct {
	Type     string          `json:"type"` // text | password | button | toggle | select
	Name     string          `json:"name"`
	Action   string          `json:"action,omitempty"`
	Chars    []string        `json:"chars,omitempty"`
	Default  string          `json:"default,omitempty"`
	ViewName string          `json:"viewName,omitempty"`
	Style    *FlexChildStyle `json:"style,omitempty"`
}

// MaxBookVarsPerSource caps persisted per-book variables stored per source (LRU evicted).
const MaxBookVarsPerSource = 64

// SourceState carries per-source runtime cookies and variables persisted in SQLite.
// When returned from worker RPCs, maps contain per-key deltas merged transactionally.
type SourceState struct {
	Cookies          map[string]string `json:"cookies,omitempty"`
	DeletedCookies   []string          `json:"deletedCookies,omitempty"`
	Variables        map[string]string `json:"variables,omitempty"`
	DeletedVariables []string          `json:"deletedVariables,omitempty"`
}

// LoginUIResult holds the rendered login form definition plus persisted infoMap values.
// Unsupported is set (with Message/LoginURL) when the source's login UI cannot be shown in-app.
type LoginUIResult struct {
	Rows        []RowUI           `json:"rows"`
	InfoMap     map[string]string `json:"infoMap"`
	Unsupported bool              `json:"unsupported,omitempty"`
	Message     string            `json:"message,omitempty"`
	LoginURL    string            `json:"loginUrl,omitempty"`
}

// LoginActionResult holds the output and updated state after executing a loginUi action.
type LoginActionResult struct {
	Message string      `json:"message,omitempty"`
	State   SourceState `json:"state"`
}

func unmarshalRuleObject[T any](data []byte, dst *T) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == `""` {
		return nil
	}
	// Real Legado Android 3.x / MD3 / legado-E exports frequently serialize ruleSearch,
	// ruleExplore, ruleBookInfo, ruleToc, and ruleContent as JSON-encoded strings.
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var embedded string
		if err := json.Unmarshal(data, &embedded); err != nil {
			return err
		}
		embedded = strings.TrimSpace(embedded)
		if embedded == "" || embedded == "null" {
			return nil
		}
		return json.Unmarshal([]byte(embedded), dst)
	}
	return json.Unmarshal(data, dst)
}

type SearchRule struct {
	CheckKeyWord string `json:"checkKeyWord,omitempty"`
	BookList     string `json:"bookList,omitempty"`
	Name         string `json:"name,omitempty"`
	Author       string `json:"author,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Intro        string `json:"intro,omitempty"`
	CoverURL     string `json:"coverUrl,omitempty"`
	WordCount    string `json:"wordCount,omitempty"`
	LastChapter  string `json:"lastChapter,omitempty"`
	UpdateTime   string `json:"updateTime,omitempty"`
	BookURL      string `json:"bookUrl,omitempty"`
}

func (r *SearchRule) UnmarshalJSON(data []byte) error {
	type alias SearchRule
	var out alias
	if err := unmarshalRuleObject(data, &out); err != nil {
		return err
	}
	*r = SearchRule(out)
	return nil
}

type BookInfoRule struct {
	Init         string `json:"init,omitempty"`
	Name         string `json:"name,omitempty"`
	Author       string `json:"author,omitempty"`
	Intro        string `json:"intro,omitempty"`
	Kind         string `json:"kind,omitempty"`
	LastChapter  string `json:"lastChapter,omitempty"`
	UpdateTime   string `json:"updateTime,omitempty"`
	CoverURL     string `json:"coverUrl,omitempty"`
	TocURL       string `json:"tocUrl,omitempty"`
	WordCount    string `json:"wordCount,omitempty"`
	CanReName    string `json:"canReName,omitempty"`
	DownloadURLs string `json:"downloadUrls,omitempty"`
	RelatedBooks string `json:"relatedBooks,omitempty"`
}

func (r *BookInfoRule) UnmarshalJSON(data []byte) error {
	type alias BookInfoRule
	var out alias
	if err := unmarshalRuleObject(data, &out); err != nil {
		return err
	}
	*r = BookInfoRule(out)
	return nil
}

type TocRule struct {
	PreUpdateJS string `json:"preUpdateJs,omitempty"`
	ChapterList string `json:"chapterList,omitempty"`
	ChapterName string `json:"chapterName,omitempty"`
	ChapterURL  string `json:"chapterUrl,omitempty"`
	FormatJS    string `json:"formatJs,omitempty"`
	IsVolume    string `json:"isVolume,omitempty"`
	IsVIP       string `json:"isVip,omitempty"`
	IsPay       string `json:"isPay,omitempty"`
	UpdateTime  string `json:"updateTime,omitempty"`
	NextTocURL  string `json:"nextTocUrl,omitempty"`
}

func (r *TocRule) UnmarshalJSON(data []byte) error {
	type alias TocRule
	var out alias
	if err := unmarshalRuleObject(data, &out); err != nil {
		return err
	}
	*r = TocRule(out)
	return nil
}

type ContentRule struct {
	Content        string `json:"content,omitempty"`
	SubContent     string `json:"subContent,omitempty"`
	Title          string `json:"title,omitempty"`
	NextContentURL string `json:"nextContentUrl,omitempty"`
	WebJS          string `json:"webJs,omitempty"`
	SourceRegex    string `json:"sourceRegex,omitempty"`
	ReplaceRegex   string `json:"replaceRegex,omitempty"`
	ImageStyle     string `json:"imageStyle,omitempty"`
	ImageDecode    string `json:"imageDecode,omitempty"`
	PayAction      string `json:"payAction,omitempty"`
	CallBackJS     string `json:"callBackJs,omitempty"`
}

func (r *ContentRule) UnmarshalJSON(data []byte) error {
	type alias ContentRule
	var out alias
	if err := unmarshalRuleObject(data, &out); err != nil {
		return err
	}
	*r = ContentRule(out)
	return nil
}

// BookSource represents a full Legado 3.x / MD3 / Sigma text book source.
type BookSource struct {
	SourceID          string            `json:"sourceId,omitempty"`
	BookSourceURL     string            `json:"bookSourceUrl"`
	BookSourceName    string            `json:"bookSourceName"`
	BookSourceGroup   string            `json:"bookSourceGroup,omitempty"`
	BookSourceType    int               `json:"bookSourceType"`
	BookURLPattern    string            `json:"bookUrlPattern,omitempty"`
	CustomOrder       int               `json:"customOrder"`
	Enabled           bool              `json:"enabled"`
	EnabledExplore    bool              `json:"enabledExplore"`
	JSLib             string            `json:"jsLib,omitempty"`
	EnabledCookieJar  bool              `json:"enabledCookieJar"`
	ConcurrentRate    string            `json:"concurrentRate,omitempty"`
	Header            string            `json:"header,omitempty"`
	LoginURL          string            `json:"loginUrl,omitempty"`
	LoginUI           string            `json:"loginUi,omitempty"`
	LoginCheckJS      string            `json:"loginCheckJs,omitempty"`
	CoverDecodeJS     string            `json:"coverDecodeJs,omitempty"`
	BookSourceComment string            `json:"bookSourceComment,omitempty"`
	VariableComment   string            `json:"variableComment,omitempty"`
	LastUpdateTime    int64             `json:"lastUpdateTime"`
	RespondTime       int64             `json:"respondTime"`
	Weight            int               `json:"weight"`
	ExploreURL        string            `json:"exploreUrl,omitempty"`
	ExploreScreen     string            `json:"exploreScreen,omitempty"`
	RuleExplore       *SearchRule       `json:"ruleExplore,omitempty"`
	SearchURL         string            `json:"searchUrl,omitempty"`
	RuleSearch        *SearchRule       `json:"ruleSearch,omitempty"`
	RuleBookInfo      *BookInfoRule     `json:"ruleBookInfo,omitempty"`
	RuleToc           *TocRule          `json:"ruleToc,omitempty"`
	RuleContent       *ContentRule      `json:"ruleContent,omitempty"`
	MainJS            string            `json:"mainJs,omitempty"`
	HomepageModules   json.RawMessage   `json:"homepageModules,omitempty"`
	EventListener     bool              `json:"eventListener,omitempty"`
	CustomButton      bool              `json:"customButton,omitempty"`
	IsTrusted         bool              `json:"isTrusted,omitempty"`
	SubID             string            `json:"subId,omitempty"`
	Cookies           map[string]string `json:"-"`
	Variables         map[string]string `json:"-"`
	OrigIndex         int               `json:"-"`
}

// SourceSummary returns lightweight metadata for paginated /sources tables without rawJson or cookies.
type SourceSummary struct {
	SourceID        string `json:"sourceId"`
	BookSourceURL   string `json:"bookSourceUrl"`
	BookSourceName  string `json:"bookSourceName"`
	BookSourceGroup string `json:"bookSourceGroup,omitempty"`
	BookSourceType  int    `json:"bookSourceType"`
	CustomOrder     int    `json:"customOrder"`
	Enabled         bool   `json:"enabled"`
	EnabledExplore  bool   `json:"enabledExplore"`
	IsTrusted       bool   `json:"isTrusted,omitempty"`
	SubID           string `json:"subId,omitempty"`
	RespondTime     int64  `json:"respondTime"`
	HasLoginUI      bool   `json:"hasLoginUi,omitempty"`
}

// SourceSummaryPage holds one paginated slice of SourceSummary entries and total match count.
type SourceSummaryPage struct {
	Items  []SourceSummary `json:"items"`
	Total  int             `json:"total"`
	Limit  int             `json:"limit"`
	Offset int             `json:"offset"`
}

// SourceFilter parameterizes paginated source summary queries.
type SourceFilter struct {
	Limit       int
	Offset      int
	Query       string
	EnabledOnly bool
	SubID       string
	// Group keeps rows whose split bookSourceGroup contains this exact token.
	Group string
	// Filter is a Legado quick filter: enabled, disabled, needLogin, noGroup, enabledExplore, disabledExplore.
	Filter string
	// Sort is a Legado sort key (manual, smart, name, url, respondTime, updateTime, enabled); empty keeps
	// the default enabled-first manual order.
	Sort string
	// Desc reverses the sort direction (Legado "reverse sort").
	Desc bool
	// SourceType filters by exact book_source_type (0=text, 1=audio, 3=file) when non-nil.
	SourceType *int
}

// SourceIDFromURL deterministically derives a stable sourceId from bookSourceUrl.
func SourceIDFromURL(rawURL string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawURL)))
	return "src_" + hex.EncodeToString(sum[:8])
}

// Normalize fills deterministic SourceID and defaults.
func (s *BookSource) Normalize() error {
	s.BookSourceURL = strings.TrimSpace(s.BookSourceURL)
	s.BookSourceName = strings.TrimSpace(s.BookSourceName)
	if s.BookSourceURL == "" || s.BookSourceName == "" {
		return errors.New("bookSourceUrl and bookSourceName are required")
	}
	if s.SourceID == "" {
		s.SourceID = SourceIDFromURL(s.BookSourceURL)
	}
	if s.RespondTime <= 0 {
		s.RespondTime = 180000
	}
	return nil
}

// IsSupportedTextSource reports whether s is a chapter (0) or file (3) text source.
func (s *BookSource) IsSupportedTextSource() bool {
	return s.BookSourceType == SourceTypeText || s.BookSourceType == SourceTypeFile
}

// IsSupportedSource reports whether s is a supported text (0), audio (1), or file (3) source.
func (s *BookSource) IsSupportedSource() bool {
	return s.BookSourceType == SourceTypeText || s.BookSourceType == SourceTypeAudio || s.BookSourceType == SourceTypeFile
}

// HasLoginUI reports whether the source defines loginUi rules or a loginUi hook inside mainJs.
func (s BookSource) HasLoginUI() bool {
	return strings.TrimSpace(s.LoginUI) != "" || strings.Contains(s.MainJS, "loginUi")
}

// HasLoginURL reports whether the source defines a non-blank loginUrl.
func (s BookSource) HasLoginURL() bool {
	return strings.TrimSpace(s.LoginURL) != ""
}

// RuleSub mirrors upstream LegadoTeam/legado RuleSub.kt.
type RuleSub struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	URL            string `json:"url"`
	Type           int    `json:"type"` // 0=bookSource, 1=rssSource, 3=replaceRule
	CustomOrder    int    `json:"customOrder"`
	AutoUpdate     bool   `json:"autoUpdate"`
	Update         int64  `json:"update"`
	UpdateInterval int    `json:"updateInterval"`
	SilentUpdate   bool   `json:"silentUpdate"`
	JS             string `json:"js,omitempty"`
	ShowRule       string `json:"showRule,omitempty"`
	SourceURL      string `json:"sourceUrl,omitempty"`
	IsTrusted      bool   `json:"isTrusted,omitempty"`
	DefaultEnabled *bool  `json:"defaultEnabled,omitempty"`
	ETag           string `json:"etag,omitempty"`
	BodySHA256     string `json:"bodySha256,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	FailCount      int    `json:"failCount,omitempty"`
	NextRetryAt    int64  `json:"nextRetryAt,omitempty"`
	MaxBodyBytes   int64  `json:"maxBodyBytes,omitempty"`
}

// IsDueAutoUpdate reports whether s should be auto-refreshed at unix timestamp now,
// honoring failure exponential backoff (NextRetryAt) before UpdateInterval.
func (s RuleSub) IsDueAutoUpdate(now int64) bool {
	if !s.AutoUpdate {
		return false
	}
	if s.NextRetryAt > 0 {
		return now >= s.NextRetryAt
	}
	intervalSec := int64(s.UpdateInterval) * 60
	if intervalSec <= 0 {
		intervalSec = 24 * 3600
	}
	return now-s.Update >= intervalSec
}

// RuleSubFetchResult carries raw subscription payload plus HTTP conditional-get metadata.
type RuleSubFetchResult struct {
	Raw         []byte
	ETag        string
	NotModified bool
}

// RuleSubRefreshOptions controls optional cleanup behaviors during RuleSub refresh.
type RuleSubRefreshOptions struct {
	PruneRemoved bool
}

// ReplaceRule mirrors standard Legado ReplaceRule JSON for import/export & chapter purification.
type ReplaceRule struct {
	ID           string `json:"id,omitempty"`
	Name         string `json:"name"`
	Group        string `json:"group,omitempty"`
	Pattern      string `json:"pattern"`
	Replacement  string `json:"replacement"`
	Scope        string `json:"scope,omitempty"`
	ScopeTitle   bool   `json:"scopeTitle"`
	ScopeContent bool   `json:"scopeContent"`
	ExcludeScope string `json:"excludeScope,omitempty"`
	IsEnabled    bool   `json:"isEnabled"`
	IsRegex      bool   `json:"isRegex"`
	TimeoutMs    int    `json:"timeoutMillisecond,omitempty"`
	Order        int    `json:"order,omitempty"`
	OrigIndex    int    `json:"-"`
}

// SearchBook is one search/explore item produced by the Legado engine.
type SearchBook struct {
	Name        string `json:"name"`
	Author      string `json:"author,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Intro       string `json:"intro,omitempty"`
	CoverURL    string `json:"coverUrl,omitempty"`
	WordCount   string `json:"wordCount,omitempty"`
	LastChapter string `json:"lastChapter,omitempty"`
	BookURL     string `json:"bookUrl"`
	SourceID    string `json:"sourceId"`
	SourceName  string `json:"sourceName"`
	SourceType  int    `json:"sourceType"`
}

// BookInfo holds parsed detail fields for one book.
type BookInfo struct {
	Name         string       `json:"name"`
	Author       string       `json:"author,omitempty"`
	Kind         string       `json:"kind,omitempty"`
	Intro        string       `json:"intro,omitempty"`
	CoverURL     string       `json:"coverUrl,omitempty"`
	WordCount    string       `json:"wordCount,omitempty"`
	LastChapter  string       `json:"lastChapter,omitempty"`
	BookURL      string       `json:"bookUrl"`
	TocURL       string       `json:"tocUrl,omitempty"`
	DownloadURLs []string     `json:"downloadUrls,omitempty"`
	RelatedBooks []SearchBook `json:"relatedBooks,omitempty"`
	SourceType   int          `json:"sourceType"`
	Variable     string       `json:"variable,omitempty"`
}

// Chapter is one TOC chapter entry.
type Chapter struct {
	Index    int    `json:"index"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	IsVolume bool   `json:"isVolume,omitempty"`
}

// AudioChapterResult holds the resolved playback URL and relay hints for one audio source chapter.
type AudioChapterResult struct {
	AudioURL    string            `json:"audioUrl"`
	Method      string            `json:"method,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	MimeType    string            `json:"mimeType,omitempty"`
	Lyric       string            `json:"lyric,omitempty"`
	PreferRelay bool              `json:"preferRelay,omitempty"`
}

// CoverResult holds fetched cover bytes and MIME type.
type CoverResult struct {
	Data        []byte `json:"data"`
	ContentType string `json:"contentType"`
}

// IsUnsupportedBrowserHTTPStatus maps ErrUnsupportedBrowser to HTTP 422.
func IsUnsupportedBrowserHTTPStatus(err error) int {
	if errors.Is(err, ErrUnsupportedBrowser) {
		return http.StatusUnprocessableEntity
	}
	return 0
}
