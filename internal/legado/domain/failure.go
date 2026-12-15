package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"bookroom/internal/legado/platform/apperr"
	"bookroom/internal/legado/platform/ssrfnet"
)

// UpstreamStatusError preserves the upstream HTTP status code and optional Retry-After seconds.
type UpstreamStatusError struct {
	StatusCode int
	RetryAfter int
}

func (e *UpstreamStatusError) Error() string {
	return fmt.Sprintf("unexpected status: %d", e.StatusCode)
}

const (
	FailureTimeout            = "timeout"
	FailureJSFailed           = "js_failed"
	FailureWebsiteFailed      = "website_failed"
	FailureSearchFailed       = "search_failed"
	FailureDiscoveryFailed    = "discovery_failed"
	FailureInfoFailed         = "info_failed"
	FailureTocFailed          = "toc_failed"
	FailureContentFailed      = "content_failed"
	FailureSearchRuleEmpty    = "search_rule_empty"
	FailureDiscoveryRuleEmpty = "discovery_rule_empty"
)

var (
	ErrUnsupportedBrowser = apperr.New(http.StatusUnprocessableEntity, apperr.CodeUnsupportedBrowserCapability,
		"source requires a browser or WebView capability that is not supported").
		WithRemediation("Disable browser-only/WebView sources or replace with pure-HTTP rules.")

	ErrChallengeDetected = apperr.New(http.StatusUnprocessableEntity, apperr.CodeChallengeRequired,
		"upstream returned a human verification or anti-bot challenge").
		WithChallenge(apperr.ChallengeOther).
		WithRemediation("Provide a valid session cookie via source login or disable this challenge-gated source.")
)

var (
	webViewOptionPattern  = regexp.MustCompile(`(?i)(?:"webview"|'webview'|webview)\s*:\s*(?:true|1|"true"|'true')`)
	webViewURLJSRe        = regexp.MustCompile(`(?i)<webjs>|@webjs:`)
	browserAPICallPattern = regexp.MustCompile(`(?i)\bjava\.(?:webView|webViewGetSource|webViewGetOverrideUrl|startBrowser|startBrowserAwait|getVerificationCode)\s*\(`)
)

// DetectBrowserFeatureInText checks URLs, rules, or scripts for unsupported browser/WebView directives.
func DetectBrowserFeatureInText(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	lower := strings.ToLower(raw)
	if !strings.Contains(lower, "web") && !strings.Contains(lower, "startbrowser") && !strings.Contains(lower, "getverificationcode") {
		return "", false
	}
	if m := webViewURLJSRe.FindString(raw); m != "" {
		return m, true
	}
	if webViewOptionPattern.MatchString(raw) {
		return "webView=true", true
	}
	if m := browserAPICallPattern.FindString(raw); m != "" {
		return strings.TrimSuffix(m, "("), true
	}
	return "", false
}

// DetectBrowserCapabilityIssues inspects a BookSource statically for browser-only features.
func DetectBrowserCapabilityIssues(src *BookSource) []string {
	if src == nil {
		return nil
	}
	var issues []string
	check := func(field, val string) {
		if feat, ok := DetectBrowserFeatureInText(val); ok {
			issues = append(issues, field+": "+feat)
		}
	}
	check("searchUrl", src.SearchURL)
	check("exploreUrl", src.ExploreURL)
	check("header", src.Header)
	check("jsLib", src.JSLib)
	check("loginCheckJs", src.LoginCheckJS)
	check("coverDecodeJs", src.CoverDecodeJS)
	if src.RuleContent.Value != nil {
		if strings.TrimSpace(src.RuleContent.Value.WebJS) != "" {
			issues = append(issues, "ruleContent.webJs")
		}
		if strings.TrimSpace(src.RuleContent.Value.SourceRegex) != "" {
			issues = append(issues, "ruleContent.sourceRegex")
		}
		check("ruleContent.content", src.RuleContent.Value.Content)
		check("ruleContent.nextContentUrl", src.RuleContent.Value.NextContentURL)
	}
	if src.RuleToc.Value != nil {
		check("ruleToc.preUpdateJs", src.RuleToc.Value.PreUpdateJS)
		check("ruleToc.chapterList", src.RuleToc.Value.ChapterList)
		check("ruleToc.chapterUrl", src.RuleToc.Value.ChapterURL)
	}
	if src.RuleBookInfo.Value != nil {
		check("ruleBookInfo.init", src.RuleBookInfo.Value.Init)
		check("ruleBookInfo.tocUrl", src.RuleBookInfo.Value.TocURL)
	}
	if src.RuleSearch.Value != nil {
		check("ruleSearch.bookList", src.RuleSearch.Value.BookList)
		check("ruleSearch.bookUrl", src.RuleSearch.Value.BookURL)
	}
	return issues
}

// browserOnlyRuleKeys are Legado rule fields that only ever execute inside a WebView, so any non-blank
// value makes the source browser-dependent (same policy as DetectBrowserCapabilityIssues).
var browserOnlyRuleKeys = map[string]bool{"webJs": true, "sourceRegex": true}

// nonRuleSourceKeys are top-level BookSource identity and prose fields that are never fetched or executed.
var nonRuleSourceKeys = map[string]bool{
	"sourceId": true, "subId": true, "bookSourceName": true, "bookSourceGroup": true,
	"bookSourceComment": true, "variableComment": true,
}

// browserHintNeedles is a cheap lowercase pre-filter: a source JSON containing none of them cannot match
// DetectBrowserFeatureInText or browserOnlyRuleKeys, so most sources skip JSON decoding entirely.
var browserHintNeedles = []string{"web", "startbrowser", "getverificationcode", "sourceregex"}

// DetectBrowserFeatureInSourceJSON scans every rule, URL, and script field of one Legado BookSource JSON
// object — including rule objects serialized as JSON strings — with DetectBrowserFeatureInText plus the
// webJs/sourceRegex field policy, and reports the first browser/WebView-only feature as "<field path>: <feature>".
// Fields are visited in sorted key order so the reported feature is deterministic.
func DetectBrowserFeatureInSourceJSON(raw []byte) (string, bool) {
	if !slicesContainFoldASCII(raw, browserHintNeedles) {
		return "", false
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", false
	}
	return scanBrowserFeatureMap("", root, true)
}

func scanBrowserFeatureMap(prefix string, m map[string]any, root bool) (string, bool) {
	keys := make([]string, 0, len(m))
	for k := range m {
		if root && nonRuleSourceKeys[k] {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if feat, ok := scanBrowserFeatureValue(path, k, m[k]); ok {
			return feat, true
		}
	}
	return "", false
}

func scanBrowserFeatureValue(path, key string, v any) (string, bool) {
	switch t := v.(type) {
	case string:
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			return "", false
		}
		if browserOnlyRuleKeys[key] {
			return path, true
		}
		if strings.HasPrefix(trimmed, "{") {
			var nested map[string]any
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				return scanBrowserFeatureMap(path, nested, false)
			}
		}
		if feat, ok := DetectBrowserFeatureInText(t); ok {
			return path + ": " + feat, true
		}
	case map[string]any:
		return scanBrowserFeatureMap(path, t, false)
	case []any:
		for i, e := range t {
			if feat, ok := scanBrowserFeatureValue(path+"["+strconv.Itoa(i)+"]", key, e); ok {
				return feat, true
			}
		}
	}
	return "", false
}

// slicesContainFoldASCII reports whether s contains any of the lowercase ASCII needles, ignoring ASCII case.
func slicesContainFoldASCII(s []byte, needles []string) bool {
	for _, needle := range needles {
		n := len(needle)
	scan:
		for i := range len(s) - n + 1 {
			for j := range n {
				c := s[i+j]
				if 'A' <= c && c <= 'Z' {
					c += 'a' - 'A'
				}
				if c != needle[j] {
					continue scan
				}
			}
			return true
		}
	}
	return false
}

// DetectChallengeResponse inspects an upstream HTTP status and body for CF/Turnstile/CAPTCHA challenges.
func DetectChallengeResponse(statusCode int, body []byte) (apperr.ChallengeKind, string, bool) {
	if len(body) == 0 && statusCode != http.StatusForbidden && statusCode != http.StatusServiceUnavailable {
		return "", "", false
	}
	sample := body
	if len(sample) > 16*1024 {
		sample = sample[:16*1024]
	}
	lower := strings.ToLower(string(sample))
	switch {
	case strings.Contains(lower, "challenges.cloudflare.com/turnstile") || strings.Contains(lower, "cf-turnstile"):
		return apperr.ChallengeCloudflareTurnstile, "Cloudflare Turnstile verification required", true
	case strings.Contains(lower, "cf-browser-verification") || strings.Contains(lower, "_cf_chl_opt") ||
		strings.Contains(lower, "just a moment...") && strings.Contains(lower, "cloudflare") ||
		strings.Contains(lower, "attention required! | cloudflare"):
		return apperr.ChallengeCloudflareIUAM, "Cloudflare browser challenge required", true
	case strings.Contains(lower, "g-recaptcha") || strings.Contains(lower, "h-captcha") ||
		strings.Contains(lower, "geetest") || strings.Contains(lower, "verify you are human") ||
		strings.Contains(lower, "captcha") && (statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable):
		return apperr.ChallengeCaptchaImage, "CAPTCHA verification required", true
	}
	return "", "", false
}

// NewUnsupportedBrowserError builds a structured unsupported_browser_capability apperr.Error.
func NewUnsupportedBrowserError(feature string) *apperr.Error {
	return apperr.New(http.StatusUnprocessableEntity, apperr.CodeUnsupportedBrowserCapability,
		"unsupported browser/WebView capability: "+feature).
		WithRemediation("Replace browser-dependent rule with pure-HTTP extraction or disable this source.")
}

// NewChallengeError builds a structured challenge_required apperr.Error.
func NewChallengeError(kind apperr.ChallengeKind, detail string) *apperr.Error {
	return apperr.ChallengeRequired(kind, detail,
		"Provide fresh session cookies via source login or disable this challenge-gated source.")
}

// ClassifyAppError maps Legado domain/script/fetch errors to structured *apperr.Error.
func ClassifyAppError(err error) *apperr.Error {
	if err == nil {
		return nil
	}
	if ae, ok := apperr.As(err); ok {
		return ae
	}
	switch {
	case errors.Is(err, ssrfnet.ErrBlocked), errors.Is(err, ssrfnet.ErrCredentialedDowngrade), errors.Is(err, ErrFetchBlocked):
		return apperr.SSRFBlocked(err.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeTimeout, "upstream request timed out").WithRetryable(true).WithCause(err)
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrBookNotFound):
		return apperr.NotFound(err.Error())
	case errors.Is(err, ErrConflict):
		return apperr.Conflict(err.Error())
	case errors.Is(err, ErrCheckTaskRunning):
		return apperr.New(http.StatusConflict, apperr.CodeCheckTaskRunning, err.Error())
	case errors.Is(err, ErrUnsupportedBrowser):
		return NewUnsupportedBrowserError(err.Error())
	case errors.Is(err, ErrChallengeDetected):
		if ae, ok := apperr.As(err); ok {
			return ae
		}
		return NewChallengeError(apperr.ChallengeOther, err.Error())
	}
	var statusErr *UpstreamStatusError
	if errors.As(err, &statusErr) {
		return classifyUpstreamStatus(statusErr.StatusCode, statusErr.RetryAfter, err)
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeTimeout, err.Error()).WithRetryable(true).WithCause(err)
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "unsupported_browser_capability") || strings.Contains(lower, "webview") || strings.Contains(lower, "startbrowser") || strings.Contains(lower, "sourceregex") || strings.Contains(lower, "getverificationcode"):
		return NewUnsupportedBrowserError(err.Error())
	case strings.Contains(lower, "challenge_required"):
		return NewChallengeError(apperr.ChallengeOther, err.Error())
	case strings.Contains(lower, "script_timeout") || strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return apperr.New(http.StatusGatewayTimeout, apperr.CodeTimeout, err.Error()).WithRetryable(true).WithCause(err)
	case strings.Contains(lower, "script_failed"):
		return apperr.New(http.StatusUnprocessableEntity, apperr.CodeScriptFailed, err.Error()).WithCause(err)
	default:
		return apperr.New(http.StatusBadGateway, apperr.CodeUpstreamError, err.Error()).WithCause(err)
	}
}

func parseUnexpectedStatusCode(lower string) (int, bool) {
	const prefix = "unexpected status:"
	idx := strings.Index(lower, prefix)
	if idx < 0 {
		return 0, false
	}
	rest := strings.TrimSpace(lower[idx+len(prefix):])
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	code, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return code, true
}

func classifyUpstreamStatus(statusCode, retryAfter int, cause error) *apperr.Error {
	detail := cause.Error()
	switch statusCode {
	case http.StatusBadRequest:
		return apperr.BadRequest(detail).WithCause(cause)
	case http.StatusUnauthorized:
		return apperr.New(http.StatusUnauthorized, apperr.CodeAuthRequired, detail).WithCause(cause)
	case http.StatusForbidden:
		return apperr.Forbidden(detail).WithCause(cause)
	case http.StatusNotFound:
		return apperr.NotFound(detail).WithCause(cause)
	case http.StatusGone:
		return apperr.New(http.StatusGone, apperr.CodeNotFound, detail).WithCause(cause)
	case http.StatusTooManyRequests:
		return apperr.RateLimited(detail, retryAfter).WithCause(cause)
	default:
		if statusCode >= 400 && statusCode < 500 {
			return apperr.New(statusCode, apperr.CodeBadRequest, detail).WithCause(cause)
		}
		return apperr.Upstream(detail, cause)
	}
}

// ClassifyCheckFailure classifies an error for CheckTaskItem failureCode and failureClass.
func ClassifyCheckFailure(err error, fallbackCode string) (code, class, msg string) {
	if err == nil {
		if fallbackCode == "" {
			return FailureWebsiteFailed, "implementation_or_rule_failed", ""
		}
		return fallbackCode, "implementation_or_rule_failed", ""
	}
	msg = strings.TrimSpace(err.Error())
	lower := strings.ToLower(msg)
	ae := ClassifyAppError(err)
	switch ae.Code {
	case apperr.CodeUnsupportedBrowserCapability:
		return FailureWebsiteFailed, string(apperr.CodeUnsupportedBrowserCapability), msg
	case apperr.CodeChallengeRequired:
		return FailureWebsiteFailed, string(apperr.CodeChallengeRequired), msg
	case apperr.CodeSSRFBlocked:
		return FailureWebsiteFailed, "security_policy_blocked", msg
	case apperr.CodeTimeout:
		return FailureTimeout, "network_timeout", msg
	case apperr.CodeScriptFailed:
		return FailureJSFailed, "source_rule_script_failed", msg
	}
	switch {
	case strings.Contains(lower, "empty search result"):
		return FailureSearchFailed, "source_search_empty_result", msg
	case strings.Contains(lower, "empty discovery result"):
		return FailureDiscoveryFailed, "source_discovery_empty_result", msg
	case strings.Contains(lower, "toc_empty") || strings.Contains(lower, "empty toc"):
		return FailureTocFailed, "source_toc_empty", msg
	case strings.Contains(lower, "content_empty") || strings.Contains(lower, "empty content"):
		return FailureContentFailed, "source_content_empty", msg
	}
	if fallbackCode != "" {
		return fallbackCode, "implementation_or_rule_failed", msg
	}
	return FailureWebsiteFailed, "implementation_or_rule_failed", msg
}
