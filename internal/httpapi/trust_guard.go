package httpapi

// Trust-boundary helpers shared by discover/serial/metadata entry points
// (fix group 4: F-21/F-22/F-24/F-25/F-45). Kept in one file so handlers only
// gain one-line guard calls and merge conflicts with other groups stay small.

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/legado"
	urlrule "bookroom/internal/legado/rule/url"
	"bookroom/internal/library"
)

// getEnabledSource loads a source for a normal-user entry point, enforcing:
//   - Enabled (and EnabledExplore when requireExplore) — disabled sources are
//     hidden as 404, matching the IDOR口径 (F-22);
//   - dynamic trust revalidation (F-24): a persisted is_trusted=1 is honoured
//     only while the source URL still matches the operator trusted hosts AND
//     its subscription (when still attached) is still trusted on a trusted
//     host. Otherwise the returned copy is downgraded to untrusted so the
//     worker never receives a stale trusted flag.
func (s *Server) getEnabledSource(ctx context.Context, sourceID string, requireExplore bool) (*legado.BookSource, error) {
	if s.Legado == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, "legado_unavailable", "legado engine not initialized")
	}
	src, err := s.Legado.GetSource(ctx, sourceID)
	if err != nil || src == nil {
		return nil, apperr.NotFound("book source not found")
	}
	if !src.Enabled || (requireExplore && !src.EnabledExplore) {
		return nil, apperr.NotFound("book source not found")
	}
	s.revalidateSourceTrust(ctx, src)
	return src, nil
}

// revalidateSourceTrust downgrades src.IsTrusted in place when the persisted
// flag no longer matches current operator/subscription state.
func (s *Server) revalidateSourceTrust(ctx context.Context, src *legado.BookSource) {
	if src == nil || !src.IsTrusted || s.Legado == nil {
		return
	}
	if !s.Legado.IsURLTrusted(src.BookSourceURL) {
		src.IsTrusted = false
		return
	}
	if strings.TrimSpace(src.SubID) == "" {
		// No subscription provenance recorded. Store-side reconciliation
		// (delete/downgrade/orphan clearing is_trusted in the same tx) is the
		// primary defence here; the URL trusted-host check above still applies.
		return
	}
	subs, err := s.Legado.ListRuleSubs(ctx)
	if err != nil {
		src.IsTrusted = false
		return
	}
	for _, sub := range subs {
		if sub.ID == src.SubID {
			if !sub.IsTrusted || !s.Legado.IsURLTrusted(sub.URL) {
				src.IsTrusted = false
			}
			return
		}
	}
	// Subscription row not found: fail closed. A dangling sub_id must never inherit the
	// trusted flag, even if its URL happens to match an operator trusted host.
	src.IsTrusted = false
}

// revalidateSourcesTrust is the batch form of revalidateSourceTrust for
// search fan-out / snapshot paths (audit2 B2-02): one ListRuleSubs call,
// then every persisted is_trusted flag is rechecked in place.
func (s *Server) revalidateSourcesTrust(ctx context.Context, sources []legado.BookSource) {
	anyTrusted := false
	for i := range sources {
		if sources[i].IsTrusted {
			anyTrusted = true
			break
		}
	}
	if !anyTrusted || s.Legado == nil {
		return
	}
	subs, err := s.Legado.ListRuleSubs(ctx)
	subByID := map[string]legado.RuleSub{}
	if err == nil {
		for _, sub := range subs {
			subByID[sub.ID] = sub
		}
	}
	for i := range sources {
		src := &sources[i]
		if !src.IsTrusted {
			continue
		}
		if !s.Legado.IsURLTrusted(src.BookSourceURL) {
			src.IsTrusted = false
			continue
		}
		if strings.TrimSpace(src.SubID) == "" {
			continue
		}
		sub, ok := subByID[src.SubID]
		if err != nil || !ok || !sub.IsTrusted || !s.Legado.IsURLTrusted(sub.URL) {
			src.IsTrusted = false
		}
	}
}

// stripClientURLOptions removes any Legado UrlOption suffix from a
// client-supplied URL (F-21). Server-generated upstream URLs (toc/chapter/
// cover from source rules) must NOT pass through here.
func stripClientURLOptions(raw string) string {
	return urlrule.StripClientOptions(strings.TrimSpace(raw))
}

// allowedClientExplorePlaceholders are the static Legado placeholders a client
// may pass in an explore URL; they are not evaluated as JavaScript.
var allowedClientExplorePlaceholders = map[string]bool{
	"key":                  true,
	"page":                 true,
	"source.key":           true,
	"source.bookSourceUrl": true,
}

// clientExploreURLHasDynamicCode reports whether a client-supplied explore URL
// carries JS segments (<js>, @js:) or a non-whitelisted {{expr}} template
// expression that renderTemplateURL would evaluate in the Goja runtime.
func clientExploreURLHasDynamicCode(raw string) bool {
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "<js>") || strings.Contains(lower, "</js>") || strings.Contains(lower, "@js:") {
		return true
	}
	for {
		i := strings.Index(raw, "{{")
		if i < 0 {
			return false
		}
		j := strings.Index(raw[i+2:], "}}")
		if j < 0 {
			return true // unterminated template still reaches the evaluator
		}
		expr := strings.TrimSpace(raw[i+2 : i+2+j])
		if !allowedClientExplorePlaceholders[expr] {
			return true
		}
		raw = raw[i+2+j+2:]
	}
}

// validateClientExploreURL rejects client-supplied explore URLs that would
// execute JavaScript in the worker unless the exact URL is one of the source
// catalog's own ExploreKind URLs (which the source author authored).
func (s *Server) validateClientExploreURL(ctx context.Context, raw string, src *legado.BookSource) error {
	if !clientExploreURLHasDynamicCode(raw) {
		return nil
	}
	if src != nil && strings.TrimSpace(src.ExploreURL) != "" {
		kinds, isStatic := legado.ParseStaticExploreKinds(src.ExploreURL)
		if !isStatic {
			if dyn, err := s.evalOrGetDynamicExploreKinds(ctx, src, false); err == nil {
				kinds = dyn
			}
		}
		for _, k := range kinds {
			if strings.TrimSpace(k.URL) == raw {
				return nil
			}
		}
	}
	return apperr.New(http.StatusBadRequest, "invalid-request", "explore url contains dynamic expressions")
}

// coverContentType validates cover bytes as a bitmap image (F-45) and returns
// the canonical Content-Type. SVG/HTML/text are rejected.
func coverContentType(data []byte) (string, bool) {
	switch library.SniffImage(data) {
	case "jpg":
		return "image/jpeg", true
	case "png":
		return "image/png", true
	case "gif":
		return "image/gif", true
	case "webp":
		return "image/webp", true
	}
	return "", false
}

// --- Per-user cooldown / concurrency limiter (F-25) ---
//
// Process-wide (Server has no field for this; server.go is owned by group 3).
// Admins are exempt: the limit targets ordinary users repeatedly triggering
// shared-work rescrapes / metadata fan-out.

type userOpLimiter struct {
	mu       sync.Mutex
	last     map[string]time.Time
	inflight map[string]int
}

var sharedUserOpLimiter = &userOpLimiter{
	last:     map[string]time.Time{},
	inflight: map[string]int{},
}

// acquireUserOp enforces a per-user cooldown and in-flight cap for kind.
// On success it returns a release func; on limit it returns a 429 apperr
// carrying Retry-After. cooldownKey scopes the cooldown (e.g. work/hash);
// pass "" for a per-user-wide cooldown.
func acquireUserOp(userID string, isAdmin bool, kind, cooldownKey string, cooldown time.Duration, maxInflight int) (func(), error) {
	if isAdmin || userID == "" {
		return func() {}, nil
	}
	now := time.Now()
	coolKey := kind + "\x00" + userID + "\x00" + cooldownKey
	flightKey := kind + "\x00" + userID
	l := sharedUserOpLimiter
	l.mu.Lock()
	defer l.mu.Unlock()
	if maxInflight > 0 && l.inflight[flightKey] >= maxInflight {
		return nil, rateLimitedErr(30)
	}
	if cooldown > 0 {
		if prev, ok := l.last[coolKey]; ok {
			if wait := cooldown - now.Sub(prev); wait > 0 {
				return nil, rateLimitedErr(int(wait.Seconds()) + 1)
			}
		}
		l.last[coolKey] = now
		// Opportunistic cleanup so the map cannot grow unboundedly.
		if len(l.last) > 4096 {
			for k, t := range l.last {
				if now.Sub(t) > time.Hour {
					delete(l.last, k)
				}
			}
		}
	}
	l.inflight[flightKey]++
	released := false
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if released {
			return
		}
		released = true
		if l.inflight[flightKey] > 0 {
			l.inflight[flightKey]--
		}
	}, nil
}

func rateLimitedErr(retryAfterSecs int) error {
	if retryAfterSecs < 1 {
		retryAfterSecs = 1
	}
	ae := apperr.New(http.StatusTooManyRequests, "rate-limited", "too many requests; retry later")
	ae.Header = http.Header{"Retry-After": {strconv.Itoa(retryAfterSecs)}}
	return ae
}
