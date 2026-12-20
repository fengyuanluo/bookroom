package legado

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/rule"
	urlrule "bookroom/internal/legado/rule/url"
	"bookroom/internal/legado/script"
	"bookroom/internal/netutil"
)

// AudioChapter resolves a single audio-source chapter (bookSourceType=1) into a validated
// playback URL, HTTP method, headers, inferred MIME type, and relay preference without running
// cleanChapterText (which strips HTML / formats novel paragraphs).
func (e *Engine) AudioChapter(ctx context.Context, src *BookSource, chapterURL, nextChapterURL string, bookOpt ...*BookInfo) (AudioChapterResult, error) {
	if src == nil {
		return AudioChapterResult{}, errors.New("legado: source is nil")
	}
	sr, err := e.openRuntime(ctx, src)
	if err != nil {
		return AudioChapterResult{}, err
	}
	defer sr.Close(ctx)

	var book *BookInfo
	if len(bookOpt) > 0 {
		book = bookOpt[0]
	}
	return e.audioChapterWithRuntime(ctx, sr, chapterURL, nextChapterURL, book)
}

func (e *Engine) audioChapterWithRuntime(ctx context.Context, sr *sourceRuntime, chapterURL, nextChapterURL string, book *BookInfo) (AudioChapterResult, error) {
	src := sr.src
	stageCtx := script.WithStage(ctx, "content")
	dbook := toDomainBook(src, book, "")
	dch := &domain.BookChapter{URL: chapterURL, BaseURL: sr.baseURL, BookURL: dbook.BookURL}

	var (
		rawPart      string
		baseForAudio = sr.baseURL
		err          error
	)

	if strings.TrimSpace(src.MainJS) != "" {
		chArg := map[string]any{"url": chapterURL}
		bookArg := sr.buildMainJSBookArg(ctx, book, "")
		rawPart, err = sr.callMainJS(stageCtx, "getContent", chArg, bookArg, nextChapterURL)
		if err != nil {
			return AudioChapterResult{}, err
		}
	} else {
		r := src.RuleContent
		if r == nil || strings.TrimSpace(r.Content) == "" {
			return AudioChapterResult{}, errors.New("legado: audio source has no content rule")
		}
		req, rerr := urlrule.BuildRequest(stageCtx, chapterURL, sr.baseURL, domain.FetchRequest{
			SourceKey:      script.NormalizeSourceKey(src.BookSourceURL),
			ConcurrentRate: sr.dsrc.ConcurrentRate,
			UseCookieJar:   sr.dsrc.EnabledCookieJar,
			Retry:          2,
		}, sr.ps.Eval)
		if rerr != nil {
			return AudioChapterResult{}, mapScriptError(rerr)
		}
		resp, ferr := urlrule.Fetch(stageCtx, sr.fetcher, req, sr.ps.Eval)
		if ferr != nil {
			return AudioChapterResult{}, mapScriptError(ferr)
		}
		if strings.TrimSpace(resp.URL) != "" {
			baseForAudio = resp.URL
		}
		analyzer := rule.NewAnalyzer(rule.Context{
			BaseURL:     resp.URL,
			RedirectURL: resp.URL,
			SourceURL:   src.BookSourceURL,
			Script:      sr.ps,
			Book:        dbook,
			Chapter:     dch,
			Source:      sr.dsrc,
			MaxRegexIn:  defaultMaxRegexIn,
		})
		rawPart, err = analyzer.GetString(stageCtx, r.Content, string(resp.Body))
		if err != nil {
			return AudioChapterResult{}, mapScriptError(err)
		}
	}

	rawPart = strings.TrimSpace(rawPart)
	if src.RuleContent != nil {
		if rr := strings.TrimSpace(src.RuleContent.ReplaceRegex); rr != "" {
			rawPart = strings.TrimSpace(applyInlineReplaceRegex(rawPart, rr))
		}
	}
	if rawPart == "" {
		return AudioChapterResult{}, errors.New("legado: audio chapter resolved to empty URL")
	}

	audioReq, err := urlrule.BuildRequest(stageCtx, rawPart, baseForAudio, domain.FetchRequest{
		Headers: map[string]string{},
	}, sr.ps.Eval)
	if err != nil {
		return AudioChapterResult{}, mapScriptError(err)
	}
	audioURLStr := strings.TrimSpace(audioReq.URL)
	audioU, err := url.Parse(audioURLStr)
	if err != nil || audioU.Host == "" {
		return AudioChapterResult{}, fmt.Errorf("legado: invalid audio URL %q", netutil.SanitizeURL(audioURLStr))
	}
	scheme := strings.ToLower(audioU.Scheme)
	if scheme != "http" && scheme != "https" {
		return AudioChapterResult{}, fmt.Errorf("%w: unsupported audio scheme %q", netutil.ErrBlocked, audioU.Scheme)
	}

	if err := e.validateAudioTargetURL(src, audioU); err != nil {
		return AudioChapterResult{}, err
	}

	sameOrigin := isSameSourceOrigin(src, audioURLStr)
	headers := map[string]string{}
	for k, v := range audioReq.Headers {
		if isBlockedAudioHeader(k) || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		headers[k] = v
	}
	for k, v := range sr.fetcher.extraHdrs {
		if isBlockedAudioHeader(k) || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		if !sameOrigin && !isHarmlessCrossOriginHeader(k) && !strings.EqualFold(k, "Referer") {
			continue
		}
		if !hasHeaderKey(headers, k) {
			headers[k] = v
		}
	}

	cookiesAttached := false
	if sr.dsrc.EnabledCookieJar && sameOrigin && sr.memCookies != nil {
		if ck := strings.TrimSpace(sr.memCookies.GetCookie(audioURLStr)); ck != "" {
			cookieKey := "Cookie"
			existing := ""
			for k, v := range headers {
				if strings.EqualFold(k, "Cookie") {
					cookieKey = k
					existing = v
					break
				}
			}
			if strings.TrimSpace(existing) == "" {
				headers[cookieKey] = ck
			} else {
				merged := script.CookieToMap(ck)
				for k, v := range script.CookieToMap(existing) {
					merged[k] = v
				}
				headers[cookieKey] = script.MapToCookie(merged)
			}
			cookiesAttached = true
		}
	}

	method := strings.ToUpper(strings.TrimSpace(audioReq.Method))
	if method == "" {
		method = http.MethodGet
	}
	preferRelay := method != http.MethodGet ||
		cookiesAttached ||
		(src.IsTrusted && sameOrigin && e.isTrustedHostURL(audioURLStr))

	if dbook.Variable != "" && dbook.BookURL != "" {
		_ = sr.vars.PutVariable(ctx, src.BookSourceURL, "bookVar:"+dbook.BookURL, dbook.Variable)
	}
	if len(headers) == 0 {
		headers = nil
	}
	return AudioChapterResult{
		AudioURL:    audioURLStr,
		Method:      method,
		Headers:     headers,
		MimeType:    InferAudioMimeType(audioU.Path),
		PreferRelay: preferRelay,
	}, nil
}

func (e *Engine) validateAudioTargetURL(src *BookSource, audioU *url.URL) error {
	e.mu.Lock()
	allowLoopback := e.allowLoopbackForTest
	trusted := append([]string(nil), e.trustedHosts...)
	e.mu.Unlock()

	policy := netutil.Policy{
		AllowLoopback: allowLoopback,
		AllowPrivate:  false,
	}
	if src != nil && src.IsTrusted && len(trusted) > 0 && isSameSourceOrigin(src, audioU.String()) {
		policy.AllowTrustedInternal = true
		policy.TrustedHosts = trusted
	}
	g, err := netutil.NewGuard(policy)
	if err != nil {
		return mapFetchError(err)
	}
	if err := g.ValidateURL(audioU); err != nil {
		return mapFetchError(err)
	}
	return nil
}

func isBlockedAudioHeader(k string) bool {
	switch http.CanonicalHeaderKey(strings.TrimSpace(k)) {
	case "Host", "Connection", "Keep-Alive", "Transfer-Encoding", "Content-Length", "Te", "Trailers", "Upgrade", "Proxy-Authenticate", "Proxy-Authorization":
		return true
	default:
		return false
	}
}

// InferAudioMimeType maps known audio/playlist URL path extensions to canonical MIME types.
func InferAudioMimeType(urlPath string) string {
	switch strings.ToLower(path.Ext(strings.TrimSpace(urlPath))) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".ogg", ".oga":
		return "audio/ogg"
	case ".opus":
		return "audio/opus"
	case ".wav":
		return "audio/wav"
	case ".flac":
		return "audio/flac"
	default:
		return ""
	}
}
