// Package httpapi implements the generated api.StrictServerInterface: thin handlers that translate between the
// OpenAPI types and the services, plus the Gin engine, spec-driven authentication and error rendering.
package httpapi

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	ginmiddleware "github.com/oapi-codegen/gin-middleware"
	sloggin "github.com/samber/slog-gin"
	"golang.org/x/sync/singleflight"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/auth"
	"bookroom/internal/config"
	"bookroom/internal/kosync"
	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/readest"
	"bookroom/internal/scrape"
	"bookroom/internal/serial"
	"bookroom/internal/stats"
	"bookroom/internal/store"
)

// Deps are the services the handlers call.
type Deps struct {
	Cfg                      *config.Config
	Store                    *store.Store
	Auth                     *auth.Service
	Lib                      *library.Service
	Sync                     *readest.Sync
	Storage                  *readest.Storage
	Replicas                 *readest.Replicas
	Vocabulary               *readest.Vocabulary
	Kosync                   *kosync.Service
	OPDS                     *opds.Catalog
	Stats                    *stats.Service
	Scrape                   *scrape.Service
	ImportFetcher            *ImportFetcher
	Legado                   *legado.Repo
	Worker                   *legadoworker.Supervisor
	Serial                   *serial.Service
	Log                      *slog.Logger
	Version                  string
	DiscoverSearchMaxSources int
	DiscoverSearchTimeout    time.Duration
	// DiscoverSearchPerSourceTimeout bounds one source search. Zero uses the default (30s).
	DiscoverSearchPerSourceTimeout time.Duration
	// DiscoverSearchConcurrency caps parallel source searches (1..16). Zero uses the default (16).
	DiscoverSearchConcurrency int
	// DiscoverImportConcurrency caps parallel chapter fetches during discover import (1..64). Zero uses the default (16).
	DiscoverImportConcurrency int
	// DiscoverImportRetryBackoff overrides the per-chapter retry delay; attempt is 0-based.
	// Tests inject zero for deterministic fast runs; nil uses 400ms/1200ms with jitter.
	DiscoverImportRetryBackoff func(attempt int) time.Duration
}

// Server implements api.StrictServerInterface.
type Server struct {
	Deps
	spec              *openapi3.T
	openapiJSON       []byte
	trustedProxies    []netip.Prefix
	security          map[string]openapi3.SecurityRequirements // "METHOD /gin/:path" -> requirements
	importGroup       singleflight.Group
	importMu          sync.Mutex
	importWaiters     map[string]*importCallWaiter
	kindsGroup        singleflight.Group
	authLimiter       *authRateLimiter
	dlLimiter         *downloadLimiter
	hitCache          *discoverHitCache
	kindsCache        exploreKindsCache
	audioResolveGroup singleflight.Group
	audioCache        *audioResolveCache
	audioGrants       *audioGrantStore
	audioHTTP         *audioStreamHTTP
	bodyBudget        *bodyBudget
	bodyBudgetMu      sync.Mutex
	preAuthSem        chan struct{}
	audioStreamSem    chan struct{}
	openapiETag       string
}

var _ api.StrictServerInterface = (*Server)(nil)

const maxErrorDetailBytes = 512

func truncateErrorDetail(msg string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = maxErrorDetailBytes
	}
	if len(msg) <= maxBytes {
		return msg
	}
	// Trim cleanly on UTF-8 rune boundaries so truncated error details are always valid JSON strings.
	cut := maxBytes
	for cut > 0 && (msg[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(msg[:cut]) + "… (truncated)"
}

const userKey = "bookroom.user"

// New loads the embedded spec and indexes its security requirements.
func New(d Deps) (*Server, error) {
	spec, err := api.GetSwagger()
	if err != nil {
		return nil, err
	}
	spec.Servers = nil
	openapiJSON, err := spec.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var proxies []netip.Prefix
	if d.Cfg != nil && len(d.Cfg.TrustedProxies) > 0 {
		proxies, err = parseTrustedProxies(d.Cfg.TrustedProxies)
		if err != nil {
			return nil, err
		}
	}
	if d.ImportFetcher == nil {
		var trusted []string
		var ht time.Duration
		if d.Cfg != nil {
			trusted = d.Cfg.TrustedSourceHosts
			ht = d.Cfg.ImportHeaderTimeout
		}
		d.ImportFetcher = NewImportFetcher(ImportFetchOptions{
			TrustedHosts:  trusted,
			HeaderTimeout: ht,
		})
	}
	var audioSecret string
	var audioTrusted []string
	if d.Cfg != nil {
		audioSecret = d.Cfg.StorageSecret
		if audioSecret == "" {
			audioSecret = d.Cfg.JWTSecret
		}
		audioTrusted = d.Cfg.TrustedSourceHosts
	}
	s := &Server{
		Deps: d, spec: spec, openapiJSON: openapiJSON, trustedProxies: proxies,
		security: map[string]openapi3.SecurityRequirements{}, authLimiter: newAuthRateLimiter(),
		dlLimiter:      sharedDownloadLimiter,
		hitCache:       newDiscoverHitCache(),
		audioCache:     newAudioResolveCache(),
		audioGrants:    newAudioGrantStore(audioSecret),
		audioHTTP:      newAudioStreamHTTP(d.ImportFetcher.allowLoopback, audioTrusted),
		importWaiters:  map[string]*importCallWaiter{},
		bodyBudget:     newBodyBudget(bodyBudgetLimit(d.Cfg)),
		preAuthSem:     make(chan struct{}, preAuthMaxConcurrent),
		audioStreamSem: make(chan struct{}, audioStreamMaxConcurrent),
	}
	sum := sha256.Sum256(openapiJSON)
	s.openapiETag = `"` + hex.EncodeToString(sum[:16]) + `"`
	for path, item := range spec.Paths.Map() {
		ginPath := toGinPath(path)
		for method, op := range item.Operations() {
			reqs := spec.Security
			if op.Security != nil {
				reqs = *op.Security
			}
			s.security[method+" "+ginPath] = reqs
		}
	}
	return s, nil
}

func parseTrustedProxies(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, raw := range list {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "/") {
			p, err := netip.ParsePrefix(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", raw, err)
			}
			out = append(out, p)
			continue
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q: %w", raw, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

func toGinPath(p string) string {
	var b strings.Builder
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			continue
		}
		b.WriteByte('/')
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			b.WriteString(":" + seg[1:len(seg)-1])
		} else {
			b.WriteString(seg)
		}
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

// Handler builds the Gin engine.
func (s *Server) Handler() http.Handler {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	proxies := s.trustedProxies
	if len(proxies) == 0 && s.Cfg != nil && len(s.Cfg.TrustedProxies) > 0 {
		var perr error
		proxies, perr = parseTrustedProxies(s.Cfg.TrustedProxies)
		if perr != nil && s.Log != nil {
			s.Log.Error("invalid trusted proxies configuration", "err", perr)
		}
	}
	if len(proxies) > 0 {
		norm := make([]string, len(proxies))
		for i, p := range proxies {
			if p.Bits() == p.Addr().BitLen() {
				norm[i] = p.Addr().String()
			} else {
				norm[i] = p.String()
			}
		}
		if err := r.SetTrustedProxies(norm); err != nil && s.Log != nil {
			s.Log.Error("set trusted proxies failed", "err", err)
		}
	} else {
		if err := r.SetTrustedProxies(nil); err != nil && s.Log != nil {
			s.Log.Error("disable trusted proxies failed", "err", err)
		}
	}
	// readest.koplugin joins "<supabase_url>/auth/v1/" with "/token", producing "//token".
	r.RemoveExtraSlash = true
	r.HandleMethodNotAllowed = true
	r.NoMethod(func(c *gin.Context) {
		s.renderError(c, apperr.New(http.StatusMethodNotAllowed, "method-not-allowed", "method not allowed"))
	})
	reqLogger := slog.New(redactQueryHandler{next: s.Log.Handler()})
	r.Use(s.recovery, requestid.New(), captureBaseResponseWriter, sloggin.NewWithConfig(reqLogger, sloggin.Config{
		WithRequestID: true, DefaultLevel: slog.LevelInfo, ClientErrorLevel: slog.LevelWarn, ServerErrorLevel: slog.LevelError,
		Filters: []sloggin.Filter{sloggin.IgnorePath("/healthz"), s.requestLogFilter},
	}), restoreResponseUnwrap, s.gzipMiddleware, s.etagMiddleware)
	r.Use(s.defaultNoStoreMiddleware, s.corsMiddleware, s.authenticate, s.limitBody, s.validator())
	strict := api.NewStrictHandlerWithOptions(s, nil, api.StrictGinServerOptions{
		RequestErrorHandlerFunc: func(c *gin.Context, err error) {
			if bodyBudgetExceeded(c) || errors.Is(err, errBodyBudgetExceeded) {
				s.renderError(c, bodyBudgetError())
				return
			}
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				s.renderError(c, apperr.TooLarge("request body too large"))
				return
			}
			s.renderError(c, apperr.BadRequest(truncateErrorDetail(err.Error(), maxErrorDetailBytes)))
		},
		HandlerErrorFunc: s.renderError,
		ResponseErrorHandlerFunc: func(c *gin.Context, err error) {
			s.Log.Warn("response write failed", "path", canonicalPath(c), "err", err)
		},
	})
	api.RegisterHandlersWithOptions(r, strict, api.GinServerOptions{
		ErrorHandler: func(c *gin.Context, err error, status int) {
			if bodyBudgetExceeded(c) || errors.Is(err, errBodyBudgetExceeded) {
				s.renderError(c, bodyBudgetError())
				return
			}
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				s.renderError(c, apperr.TooLarge("request body too large"))
				return
			}
			s.renderError(c, apperr.New(status, "bad-request", truncateErrorDetail(err.Error(), maxErrorDetailBytes)))
		},
	})
	// Register retired v1 410 routes (all discover/legado/serial endpoints are OpenAPI-generated above).
	s.registerRetiredRoutes(r)
	s.validateRouteSecurity(r)
	// Pure API server: BOOKROOM_WEB_DIR static hosting removed (Web runs in standalone Next.js container).
	return r
}

func (s *Server) Close() {
	if s != nil && s.authLimiter != nil {
		s.authLimiter.Close()
	}
}

func (s *Server) defaultNoStoreMiddleware(c *gin.Context) {
	p := c.Request.URL.Path
	if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/auth/") || strings.HasPrefix(p, "/opds/") || p == "/opds" || strings.HasPrefix(p, "/kosync/") {
		c.Header("Cache-Control", "private, no-store")
	}
	c.Next()
}

func (s *Server) importFetcher() *ImportFetcher {
	if s.ImportFetcher != nil {
		return s.ImportFetcher
	}
	return NewImportFetcher(ImportFetchOptions{})
}

// corsMiddleware implements CORS with a same-origin default (F-49): no configured origins means no
// cross-origin access at all. "*" must be configured explicitly to allow every origin. Credentials
// are never allowed cross-origin (the API authenticates with bearer/device keys, not cookies).
func (s *Server) corsMiddleware(c *gin.Context) {
	origin := strings.TrimSpace(c.GetHeader("Origin"))
	if origin == "" {
		c.Next()
		return
	}
	allowed, wildcard := s.corsOriginAllowed(origin)
	isPreflight := c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != ""
	if allowed {
		c.Header("Vary", "Origin")
		if wildcard {
			c.Header("Access-Control-Allow-Origin", "*")
		} else {
			c.Header("Access-Control-Allow-Origin", origin)
		}
		c.Header("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Disposition, ETag, X-Content-Length, X-Proxy-Upstream-Status, Retry-After, RateLimit, RateLimit-Policy, X-Request-ID")
		if isPreflight {
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Range, apikey, x-auth-user, x-auth-key, x-notion-token, X-Upstream-Authorization, X-Request-ID")
			c.Header("Access-Control-Max-Age", "43200")
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
		return
	}
	if isPreflight {
		if s.isSameOriginRequest(c, origin) {
			c.Header("Vary", "Origin")
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Range, apikey, x-auth-user, x-auth-key, x-notion-token, X-Upstream-Authorization, X-Request-ID")
			c.Header("Access-Control-Max-Age", "43200")
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Header("Vary", "Origin")
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if isUnsafeCORSMethod(c.Request.Method) && !s.isSameOriginRequest(c, origin) {
		c.Header("Vary", "Origin")
		s.renderError(c, apperr.Forbidden("cross-origin request blocked by CORS policy"))
		c.Abort()
		return
	}
	c.Next()
}

func isUnsafeCORSMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func firstForwardedProto(raw string) string {
	first, _, _ := strings.Cut(raw, ",")
	p := strings.ToLower(strings.TrimSpace(first))
	if p == "https" || p == "http" {
		return p
	}
	return ""
}

func parseCleanHTTPOrigin(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	return u, true
}

func sameOriginEqual(expected, origin string) bool {
	eu, ok1 := parseCleanHTTPOrigin(expected)
	ou, ok2 := parseCleanHTTPOrigin(origin)
	if !ok1 || !ok2 {
		return false
	}
	return strings.EqualFold(eu.Scheme, ou.Scheme) && strings.EqualFold(eu.Host, ou.Host)
}

func (s *Server) isSameOriginRequest(c *gin.Context, origin string) bool {
	ou, ok := parseCleanHTTPOrigin(origin)
	if !ok {
		return false
	}
	// When PublicURL is configured, it is the sole authoritative external origin; never fall back to Host or http downgrade.
	if s.Cfg != nil && strings.TrimSpace(s.Cfg.PublicURL) != "" {
		return sameOriginEqual(s.Cfg.PublicURL, origin)
	}
	// Behind a trusted proxy, the proxy-derived baseURL (including X-Forwarded-Proto/Host) is authoritative.
	if s.fromTrustedProxy(c.Request.RemoteAddr) {
		base := s.baseURL(c)
		return base != "" && sameOriginEqual(base, origin)
	}
	host := strings.TrimSpace(c.Request.Host)
	if host == "" || !strings.EqualFold(ou.Host, host) {
		return false
	}
	if c.Request.TLS != nil || firstForwardedProto(c.GetHeader("X-Forwarded-Proto")) == "https" {
		return strings.EqualFold(ou.Scheme, "https")
	}
	return true
}

func (s *Server) corsOriginAllowed(origin string) (allowed, wildcard bool) {
	if s.Cfg == nil {
		return false, false
	}
	for _, o := range s.Cfg.CORSOrigins {
		o = strings.TrimSpace(o)
		if o == "*" {
			return true, true
		}
		if strings.EqualFold(o, origin) {
			return true, false
		}
	}
	return false, false
}

// retiredRoutes are the hand-written 410 endpoints. They are the only registered routes without an
// OpenAPI security entry, and authenticate must let them through to their 410 handler (F-50).
var retiredRoutes = map[string]bool{
	"GET /api/opds/proxy": true, "HEAD /api/opds/proxy": true,
	"POST /api/kosync": true, "POST /api/bookorbit": true, "POST /api/grimmory": true,
	"POST /api/hardcover/graphql": true,
	"POST /api/notion/:s1":        true, "GET /api/notion/:s1/:s2": true,
	"PATCH /api/notion/:s1/:s2": true, "DELETE /api/notion/:s1/:s2": true,
	"GET /api/notion/:s1/:s2/:s3": true, "POST /api/notion/:s1/:s2/:s3": true,
	"PATCH /api/notion/:s1/:s2/:s3":               true,
	"POST /api/search-source/proxy":               true,
	"GET /api/v1/search-sources/recommendations":  true,
	"POST /api/v1/search-sources/:sourceId/token": true,
}

// validateRouteSecurity fails startup when a registered route has no security entry and is not an
// explicitly retired route, so spec/handler drift can never silently become an open endpoint (F-50).
func (s *Server) validateRouteSecurity(r *gin.Engine) {
	for _, route := range r.Routes() {
		key := route.Method + " " + route.Path
		if _, ok := s.security[key]; ok || retiredRoutes[key] {
			continue
		}
		panic("httpapi: route " + key + " has no OpenAPI security entry; refusing to serve it unauthenticated")
	}
}

// requestLogFilter keeps routine successful reads out of the Info log (F-53): cover walls and
// catalog polling would otherwise write one synchronous log line per request. Errors, writes and
// auth traffic are always logged; everything is logged when Debug is enabled.
func (s *Server) requestLogFilter(c *gin.Context) bool {
	if s.Log != nil && s.Log.Enabled(c.Request.Context(), slog.LevelDebug) {
		return true
	}
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		return true
	}
	status := c.Writer.Status()
	if status < 200 || status >= 400 {
		return true
	}
	switch canonicalPath(c) {
	case "/api/v1/books/:hash/cover", "/opds/books/:hash/cover", "/openapi.json",
		"/api/v1/discover/cover", "/api/v1/explore/catalog", "/api/v1/discover/catalog":
		return false
	}
	return true
}

// ── gzip + ETag (F-53) ──

type gzipResponseWriter struct {
	gin.ResponseWriter
	gz          *gzip.Writer
	decided     bool
	compress    bool
	wroteHeader bool
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	h := w.Header()
	ct := strings.ToLower(h.Get("Content-Type"))
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" ||
		strings.HasPrefix(ct, "text/event-stream") {
		return
	}
	switch {
	case strings.HasPrefix(ct, "application/json"), strings.HasPrefix(ct, "application/problem+json"),
		strings.HasPrefix(ct, "text/"), strings.Contains(ct, "xml"), strings.Contains(ct, "javascript"):
		w.compress = true
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		addVaryHeader(h, "Accept-Encoding")
		if etag := h.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
			h.Set("ETag", "W/"+etag)
		}
		w.gz = gzip.NewWriter(w.ResponseWriter)
	}
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified {
		w.decide()
	}
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) WriteHeaderNow() {
	if !w.wroteHeader {
		w.WriteHeader(w.Status())
	}
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.compress && w.gz != nil {
		return w.gz.Write(b)
	}
	return w.ResponseWriter.Write(b)
}

// WriteString and ReadFrom must not bypass compression via the embedded writer.
func (w *gzipResponseWriter) WriteString(str string) (int, error) {
	return w.Write([]byte(str))
}

func (w *gzipResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.compress {
		if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
			return rf.ReadFrom(r)
		}
	}
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *gzipResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK) // decide encoding before any compressed bytes (B2-17)
	}
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	w.ResponseWriter.Flush()
}

func (w *gzipResponseWriter) close() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz = nil
	}
}

// gzipMiddleware compresses textual responses (catalog, OPDS feeds, openapi.json, JSON lists)
// when the client accepts it. SSE, ranges and already-encoded/binary bodies pass through.
func (s *Server) gzipMiddleware(c *gin.Context) {
	if c.Request.Method == http.MethodHead || c.GetHeader("Range") != "" ||
		!acceptsGzip(c.GetHeader("Accept-Encoding")) {
		c.Next()
		return
	}
	gw := &gzipResponseWriter{ResponseWriter: c.Writer}
	c.Writer = gw
	defer gw.close()
	c.Next()
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(name, "gzip") || name == "*" {
			q := 1.0
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(k, "q") {
					if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
						q = f
					}
				}
			}
			if q > 0 {
				return true
			}
		}
	}
	return false
}

// etagCapture buffers a small GET response so it can carry a strong ETag and answer
// If-None-Match with 304. Bodies over the cap flush through untouched.
type etagCapture struct {
	gin.ResponseWriter
	buf     bytes.Buffer
	status  int
	flushed bool
}

const etagMaxBodyBytes = 4 << 20

func (w *etagCapture) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *etagCapture) WriteHeader(code int)        { w.status = code }
func (w *etagCapture) WriteHeaderNow() {
	if !w.flushed {
		w.flush()
	}
}
func (w *etagCapture) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.flushed {
		return w.ResponseWriter.Write(b)
	}
	if w.buf.Len()+len(b) > etagMaxBodyBytes {
		w.flush()
		return w.ResponseWriter.Write(b)
	}
	return w.buf.Write(b)
}
func (w *etagCapture) WriteString(str string) (int, error) {
	return w.Write([]byte(str))
}

func (w *etagCapture) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *etagCapture) Flush() {
	w.flush()
	w.ResponseWriter.Flush()
}
func (w *etagCapture) flush() {
	if w.flushed {
		return
	}
	w.flushed = true
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
	if w.buf.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		w.buf.Reset()
	}
}

func etagRoute(cp string) bool {
	switch cp {
	case "/openapi.json", "/opds", "/opds/books", "/opds/shelves", "/opds/tags", "/opds/search",
		"/opds/opensearch.xml", "/api/v1/explore/catalog", "/api/v1/discover/catalog",
		"/api/v1/metadata/providers", "/api/v1/sources":
		return true
	}
	return false
}

func (s *Server) etagMiddleware(c *gin.Context) {
	if c.Request.Method != http.MethodGet || !etagRoute(canonicalPath(c)) {
		c.Next()
		return
	}
	capw := &etagCapture{ResponseWriter: c.Writer}
	c.Writer = capw
	c.Next()
	if capw.flushed {
		return
	}
	body := capw.buf.Bytes()
	status := capw.status
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK || len(body) == 0 || capw.Header().Get("ETag") != "" {
		capw.flush()
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	capw.Header().Set("ETag", etag)
	capw.Header().Add("Vary", "Accept-Encoding")
	if ifNoneMatch(c.GetHeader("If-None-Match"), etag) {
		capw.Header().Del("Content-Length")
		capw.Header().Del("Content-Type")
		capw.ResponseWriter.WriteHeader(http.StatusNotModified)
		return
	}
	capw.Header().Set("Content-Length", strconv.Itoa(len(body)))
	capw.flush()
}

func ifNoneMatch(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(p, "W/")
		if p == "*" || p == etag {
			return true
		}
	}
	return false
}

func canonicalPath(c *gin.Context) string {
	if fp := c.FullPath(); fp != "" {
		return fp
	}
	return path.Clean("/" + c.Request.URL.Path)
}

func cleanRequestPath(p string) string {
	trailing := len(p) > 1 && strings.HasSuffix(p, "/")
	cleaned := path.Clean("/" + p)
	if trailing && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

const (
	maxBytesCtxKey     = "bookroom.maxBytesTooLarge"
	baseResponseCtxKey = "bookroom.baseResponseWriter"
)

type unwrapResponseWriter struct {
	gin.ResponseWriter
	raw http.ResponseWriter
}

func (u unwrapResponseWriter) Unwrap() http.ResponseWriter { return u.raw }

func (u unwrapResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := u.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(u.ResponseWriter, r)
}

func captureBaseResponseWriter(c *gin.Context) {
	c.Set(baseResponseCtxKey, http.ResponseWriter(c.Writer))
	c.Next()
}

func restoreResponseUnwrap(c *gin.Context) {
	if raw, ok := c.Get(baseResponseCtxKey); ok {
		if rw, ok := raw.(http.ResponseWriter); ok {
			c.Writer = unwrapResponseWriter{ResponseWriter: c.Writer, raw: rw}
		}
	}
	c.Next()
}

type trackedMaxBytesReader struct {
	rc       io.ReadCloser
	tooLarge *atomic.Bool
}

func (r *trackedMaxBytesReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			r.tooLarge.Store(true)
		}
	}
	return n, err
}

func (r *trackedMaxBytesReader) Close() error {
	return r.rc.Close()
}

// InvalidateDiscoverKindsCache clears cached ExploreKind entries (e.g. after background RuleSub refresh).
func (s *Server) InvalidateDiscoverKindsCache() {
	s.kindsCache.clear()
}

// Body tiers (foundation contract, F-02/F-52). Zero Config values fall back to the defaults so a
// Config built directly (tests, embeddings) gets the same ceilings as one loaded from the env.
func bodyLimitOr(v, def int64) int64 {
	if v <= 0 {
		return def
	}
	return v
}

func (s *Server) authBodyLimit() int64 {
	if s.Cfg == nil {
		return 16384
	}
	return bodyLimitOr(s.Cfg.BodyLimitAuthBytes, 16384)
}
func (s *Server) jsonBodyLimit() int64 {
	if s.Cfg == nil {
		return 1048576
	}
	return bodyLimitOr(s.Cfg.BodyLimitJSONBytes, 1048576)
}
func (s *Server) syncBodyLimit() int64 {
	if s.Cfg == nil {
		return 16777216
	}
	return bodyLimitOr(s.Cfg.BodyLimitSyncBytes, 16777216)
}
func (s *Server) importBodyLimit() int64 {
	if s.Cfg == nil {
		return 33554432
	}
	return bodyLimitOr(s.Cfg.BodyLimitImportBytes, 33554432)
}
func bodyBudgetLimit(cfg *config.Config) int64 {
	if cfg == nil {
		return 268435456
	}
	return bodyLimitOr(cfg.GlobalBodyBudgetBytes, 268435456)
}
func (s *Server) maxUpload() int64 {
	if s.Cfg == nil || s.Cfg.MaxUpload <= 0 {
		return 2147483648
	}
	return s.Cfg.MaxUpload
}

// isPreAuthRoute reports the public/credential endpoints that get the smallest body tier and a
// bounded concurrency slot, so unauthenticated traffic cannot amplify memory (F-02).
func isPreAuthRoute(method, cp string) bool {
	switch cp {
	case "/api/v1/auth/login", "/api/v1/auth/refresh", "/api/v1/auth/logout",
		"/auth/v1/token", "/kosync/users/create":
		return method == http.MethodPost
	}
	return false
}

// isAudioStreamRoute reports long-lived audio/HLS stream routes bounded by their own
// dedicated audioStreamSem so active streams never starve auth endpoints (R2-S1-01).
func isAudioStreamRoute(method, cp string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	return cp == "/api/v1/audio/stream/:token" || strings.HasPrefix(cp, "/api/v1/audio/stream/")
}

func isAuthTierRoute(method, cp string) bool {
	if isPreAuthRoute(method, cp) {
		return true
	}
	switch cp {
	case "/api/v1/me/password", "/api/v1/users/:userId/password":
		return method == http.MethodPut
	case "/api/v1/users", "/api/v1/devices":
		return method == http.MethodPost
	case "/auth/v1/logout":
		return method == http.MethodPost
	}
	return false
}

func isSyncTierRoute(cp string) bool {
	switch cp {
	case "/api/sync", "/api/sync/vocabulary", "/api/sync/replicas", "/api/sync/replica-keys",
		"/api/storage/upload", "/api/storage/download", "/api/storage/list", "/api/storage/delete",
		"/kosync/syncs/progress":
		return true
	}
	return false
}

func isImportTierRoute(method, cp string) bool {
	if method != http.MethodPost && method != http.MethodPut && method != http.MethodPatch {
		return false
	}
	switch cp {
	case "/api/v1/legado/sources/import/preview", "/api/v1/legado/sources/import/commit",
		"/api/v1/legado/replace-rules/import/preview", "/api/v1/legado/replace-rules/import/commit",
		"/api/v1/legado/sources", "/api/v1/legado/sources/:sourceId",
		"/api/v1/legado/replace-rules", "/api/v1/legado/replace-rules/:ruleId",
		"/api/v1/legado/rule-subs":
		return true
	}
	return false
}

const (
	preAuthMaxConcurrent     = 64
	audioStreamMaxConcurrent = 64
)

// bodyBudget is the global in-flight request-body byte budget (F-02). Known Content-Lengths are
// reserved before a byte is read; unknown lengths are charged as they stream in. Admission is
// non-blocking: over budget is an immediate retryable 429, never an unbounded queue.
type bodyBudget struct {
	limit int64
	used  atomic.Int64
}

func newBodyBudget(limit int64) *bodyBudget {
	if limit <= 0 {
		limit = 268435456
	}
	return &bodyBudget{limit: limit}
}

// reserve charges n bytes (capped at the whole budget so one legitimately large request can still
// proceed on an idle server) and reports whether admission was granted.
func (b *bodyBudget) reserve(n int64) (int64, bool) {
	if n <= 0 {
		return 0, true
	}
	if n > b.limit {
		n = b.limit
	}
	for {
		used := b.used.Load()
		if used+n > b.limit {
			return 0, false
		}
		if b.used.CompareAndSwap(used, used+n) {
			return n, true
		}
	}
}

func (b *bodyBudget) release(n int64) {
	if n > 0 {
		b.used.Add(-n)
	}
}

const bodyBudgetCtxKey = "bookroom.bodyBudgetExceeded"

// budgetReader charges streamed body bytes against the global budget as they are read.
// capTotal, when > 0, caps cumulative bytes reserved (uploads stream to disk, so their
// reservation is bounded by the import tier even when the transfer is larger).
type budgetReader struct {
	rc       io.ReadCloser
	budget   *bodyBudget
	charged  *atomic.Int64
	exceeded *atomic.Bool
	capTotal int64
}

func (r *budgetReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 {
		charge := int64(n)
		if r.capTotal > 0 {
			if remaining := r.capTotal - r.charged.Load(); remaining <= 0 {
				// Upload already reserved its capped share; stream the rest uncounted.
				return n, err
			} else if charge > remaining {
				charge = remaining
			}
		}
		if got, ok := r.budget.reserve(charge); ok {
			r.charged.Add(got)
		} else {
			r.exceeded.Store(true)
			return 0, errBodyBudgetExceeded
		}
	}
	return n, err
}

func (r *budgetReader) Close() error { return r.rc.Close() }

var errBodyBudgetExceeded = errors.New("global request body budget exceeded")

func bodyBudgetError() *apperr.Error {
	ae := apperr.New(http.StatusTooManyRequests, "rate-limited", "server busy: too many request bodies in flight; retry shortly")
	ae.Header = http.Header{"Retry-After": {"2"}}
	return ae
}

// limitBody bounds request bodies by route tier, admits them against the global byte budget and
// caps pre-auth concurrency (F-02/F-52). Uploads stream under BOOKROOM_MAX_UPLOAD_BYTES.
func (s *Server) limitBody(c *gin.Context) {
	cp := canonicalPath(c)
	method := c.Request.Method
	isUpload := strings.HasPrefix(cp, "/api/storage/objects/") || isBookUpload(method, cp)
	isLongOp := isUpload || cp == "/api/v1/books/import" || cp == "/api/v1/discover/search" || cp == "/api/v1/discover/import" ||
		cp == "/api/v1/works/:workId/check-update" || cp == "/api/v1/works/:workId/rescrape" ||
		cp == "/api/v1/legado/rule-subs/:subId/refresh" ||
		cp == "/api/v1/legado/sources/check" ||
		isBookDownload(method, cp)
	if isLongOp && (method == http.MethodGet || method == http.MethodHead || method == http.MethodPost || method == http.MethodPut) {
		rc := http.NewResponseController(c.Writer)
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Minute))
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Minute))
	}
	if isPreAuthRoute(method, cp) && s.preAuthSem != nil {
		select {
		case s.preAuthSem <- struct{}{}:
			defer func() { <-s.preAuthSem }()
		default:
			c.Header("Connection", "close")
			s.renderError(c, bodyBudgetError())
			c.Abort()
			return
		}
	}
	if isAudioStreamRoute(method, cp) && s.audioStreamSem != nil {
		select {
		case s.audioStreamSem <- struct{}{}:
			defer func() { <-s.audioStreamSem }()
		default:
			c.Header("Connection", "close")
			s.renderError(c, bodyBudgetError())
			c.Abort()
			return
		}
	}
	if c.Request.Body == nil || c.Request.ContentLength == 0 {
		c.Next()
		return
	}
	var limit int64
	switch {
	case isUpload:
		limit = s.maxUpload() + 1<<20
	case isPutBookCover(method, cp):
		limit = 10<<20 + 64<<10 // spec: cover images up to 10 MiB
	case isAuthTierRoute(method, cp):
		limit = s.authBodyLimit()
	case isSyncTierRoute(cp):
		limit = s.syncBodyLimit()
	case isImportTierRoute(method, cp):
		limit = s.importBodyLimit()
	default:
		limit = s.jsonBodyLimit()
	}
	// A declared length over the tier ceiling is rejected before reading a byte.
	if c.Request.ContentLength > limit {
		c.Header("Connection", "close")
		s.renderError(c, apperr.TooLarge("request body too large"))
		c.Abort()
		return
	}
	budget := s.getBodyBudget()
	exceeded := &atomic.Bool{}
	c.Set(bodyBudgetCtxKey, exceeded)
	charged := &atomic.Int64{}
	if c.Request.ContentLength > 0 {
		// Reserve up front. Uploads stream to disk, so cap their reservation at the import tier:
		// the budget bounds memory pressure, not total transfer size.
		reserve := c.Request.ContentLength
		if isUpload && reserve > s.importBodyLimit() {
			reserve = s.importBodyLimit()
		}
		got, ok := budget.reserve(reserve)
		if !ok {
			c.Header("Connection", "close")
			s.renderError(c, bodyBudgetError())
			c.Abort()
			return
		}
		charged.Store(got)
		defer budget.release(charged.Load())
	} else {
		defer func() { budget.release(charged.Load()) }()
	}
	flag := &atomic.Bool{}
	c.Set(maxBytesCtxKey, flag)
	body := &trackedMaxBytesReader{
		rc:       http.MaxBytesReader(c.Writer, c.Request.Body, limit),
		tooLarge: flag,
	}
	if c.Request.ContentLength < 0 {
		br := &budgetReader{rc: body, budget: budget, charged: charged, exceeded: exceeded}
		if isUpload {
			br.capTotal = s.importBodyLimit()
		}
		c.Request.Body = br
	} else {
		c.Request.Body = body
	}
	c.Next()
}

// getBodyBudget returns the process-wide body budget, lazily initializing it so struct-literal
// Servers in tests are safe under concurrent requests.
func (s *Server) getBodyBudget() *bodyBudget {
	s.bodyBudgetMu.Lock()
	defer s.bodyBudgetMu.Unlock()
	if s.bodyBudget == nil {
		s.bodyBudget = newBodyBudget(bodyBudgetLimit(s.Cfg))
	}
	return s.bodyBudget
}

func isBookUpload(method, cp string) bool {
	return method == http.MethodPost && cp == "/api/v1/books"
}

func isBookDownload(method, cp string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	return cp == "/api/v1/books/:hash/file" || cp == "/opds/books/:hash/file"
}

func isPutBookCover(method, cp string) bool {
	if method != http.MethodPut {
		return false
	}
	if cp == "/api/v1/books/:hash/cover" {
		return true
	}
	return strings.HasPrefix(cp, "/api/v1/books/") && strings.HasSuffix(cp, "/cover") && strings.Count(cp, "/") == 5
}

// validator checks native API requests against the spec (types, enums, lengths, patterns), so agents get
// precise 400s. Multipart uploads and binary cover uploads are excluded: validation would buffer the whole body.
func (s *Server) validator() gin.HandlerFunc {
	v := ginmiddleware.OapiRequestValidatorWithOptions(s.spec, &ginmiddleware.Options{
		SilenceServersWarning: true,
		// Handlers decode the raw body themselves: re-binding the validated value would turn an explicit JSON
		// null into an absent member (BookStateUpdate distinguishes the two).
		DiscardValidatedValue: true,
		Options: openapi3filter.Options{
			AuthenticationFunc: func(context.Context, *openapi3filter.AuthenticationInput) error { return nil },
			MultiError:         false,
		},
		ErrorHandler: func(c *gin.Context, message string, status int) {
			if bodyBudgetExceeded(c) {
				s.renderError(c, bodyBudgetError())
				c.Abort()
				return
			}
			if flagVal, ok := c.Get(maxBytesCtxKey); ok {
				if flag, ok := flagVal.(*atomic.Bool); ok && flag.Load() {
					s.renderError(c, apperr.TooLarge("request body too large"))
					c.Abort()
					return
				}
			}
			if strings.Contains(message, "http: request body too large") {
				s.renderError(c, apperr.TooLarge("request body too large"))
				c.Abort()
				return
			}
			if message == routers.ErrMethodNotAllowed.Error() {
				s.renderError(c, apperr.New(http.StatusMethodNotAllowed, "method-not-allowed", "method not allowed"))
				c.Abort()
				return
			}
			message = strings.TrimPrefix(message, "error in openapi3filter.RequestError: ")
			s.renderError(c, apperr.New(status, "invalid-request", truncateErrorDetail(message, maxErrorDetailBytes)))
			c.Abort()
		},
	})
	return func(c *gin.Context) {
		if c.FullPath() == "" {
			c.Next()
			return
		}
		cp := canonicalPath(c)
		// Auth-tier endpoints are decoded once by the strict handler under a 16 KiB ceiling with
		// explicit field-length checks; running the validator there would buffer the body a
		// second time for no extra safety (F-02).
		if !strings.HasPrefix(cp, "/api/v1/") ||
			strings.HasPrefix(cp, "/api/v1/search-sources/") ||
			isAuthTierRoute(c.Request.Method, cp) ||
			isBookUpload(c.Request.Method, cp) || isPutBookCover(c.Request.Method, cp) {
			c.Next()
			return
		}
		cleaned := cleanRequestPath(c.Request.URL.Path)
		if cleaned != c.Request.URL.Path {
			origReq := c.Request
			reqCopy := *origReq
			urlCopy := *origReq.URL
			urlCopy.Path = cleaned
			if urlCopy.RawPath != "" {
				cleanRaw := cleanRequestPath(urlCopy.RawPath)
				if dec, err := url.PathUnescape(cleanRaw); err == nil && dec == cleaned {
					urlCopy.RawPath = cleanRaw
				} else {
					urlCopy.RawPath = ""
				}
			}
			reqCopy.URL = &urlCopy
			c.Request = &reqCopy
			defer func() {
				origReq.Body = reqCopy.Body
				c.Request = origReq
			}()
		}
		v(c)
	}
}

func (s *Server) recovery(c *gin.Context) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(r)
			}
			if s.Log != nil {
				s.Log.Error("panic", "path", redactPath(canonicalPath(c)), "panic", redactSensitiveText(fmt.Sprint(r)))
			}
			s.renderError(c, errors.New("internal error"))
			c.Abort()
		}
	}()
	c.Next()
}

// authenticate enforces the operation's `security` from the spec: alternatives are OR-ed, schemes inside one
// requirement AND-ed, and the bearerAuth scope "admin" requires an admin.
func (s *Server) authenticate(c *gin.Context) {
	fp := c.FullPath()
	if fp == "" {
		// No route matched: Gin answers 404/405 and no handler runs, so there is nothing to guard.
		return
	}
	reqs, known := s.security[c.Request.Method+" "+fp]
	if !known {
		if retiredRoutes[c.Request.Method+" "+fp] {
			return
		}
		// Fail closed (F-50): a registered route without a security entry is a spec/handler
		// drift bug, never a public endpoint.
		s.Log.Error("route without security entry blocked", "method", c.Request.Method, "route", fp)
		s.renderError(c, apperr.Unauthorized("Not authenticated"))
		c.Abort()
		return
	}
	if len(reqs) == 0 {
		// Explicitly public in the spec (security: []). Signed storage objects still have to
		// belong to a live account whose credentials have not changed since issuance (F-48).
		if fp == "/api/storage/objects/:token" {
			s.checkStorageGrantAccount(c)
		}
		return
	}
	var lastErr error
	for _, req := range reqs {
		if len(req) == 0 {
			return
		}
		u, callerTok, err := s.satisfy(c, req)
		if err == nil {
			c.Set(userKey, u)
			if callerTok != "" {
				c.Request = c.Request.WithContext(withCallerToken(c.Request.Context(), callerTok))
			}
			return
		}
		lastErr = err
	}
	if c.Request.ContentLength != 0 {
		c.Header("Connection", "close")
	}
	s.renderError(c, lastErr)
	c.Abort()
}

func bodyBudgetExceeded(c *gin.Context) bool {
	if v, ok := c.Get(bodyBudgetCtxKey); ok {
		if flag, ok := v.(*atomic.Bool); ok {
			return flag.Load()
		}
	}
	return false
}

// storageGrantClaims mirrors readest.Storage's signed JWT grant payload so HMAC verification runs
// before any SQLite account lookup (S1-05).
type storageGrantClaims struct {
	jwt.RegisteredClaims
	Key          string `json:"key"`
	Op           string `json:"op"`
	TokenVersion *int64 `json:"tv,omitempty"`
}

func (s *Server) storageSigningSecret() string {
	if s.Cfg == nil {
		return ""
	}
	if s.Cfg.StorageSecret != "" {
		return s.Cfg.StorageSecret
	}
	return s.Cfg.JWTSecret
}

// checkStorageGrantAccount verifies the signed storage JWT's HMAC signature BEFORE querying
// the account cache/store, then rejects grants whose account was deleted or whose credentials
// changed after issuance (F-48, S1-05).
func (s *Server) checkStorageGrantAccount(c *gin.Context) {
	if s.Auth == nil {
		return
	}
	token := c.Param("token")
	secret := s.storageSigningSecret()
	if secret == "" {
		return
	}
	expectedOp := "get"
	if c.Request.Method == http.MethodPut {
		expectedOp = "put"
	}
	var claims storageGrantClaims
	_, err := jwt.ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) {
		return []byte("storage:" + secret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || claims.Op != expectedOp || claims.Subject == "" || !strings.HasPrefix(claims.Key, claims.Subject+"/") {
		s.renderError(c, apperr.Forbidden("Invalid or expired signature"))
		c.Abort()
		return
	}
	u, err := s.Auth.UserCached(c.Request.Context(), claims.Subject)
	if err != nil {
		s.renderError(c, apperr.Forbidden("Invalid or expired signature"))
		c.Abort()
		return
	}
	if claims.TokenVersion != nil {
		if *claims.TokenVersion != u.TokenVersion {
			s.renderError(c, apperr.Forbidden("Invalid or expired signature"))
			c.Abort()
			return
		}
		return
	}
	// Legacy tokens without tv: iat has one-second granularity; only reject when the credential
	// change is unambiguously after the issuance second.
	if claims.IssuedAt != nil && claims.IssuedAt.Unix() > 0 && u.UpdatedAt.UnixMilli() > (claims.IssuedAt.Unix()+1)*1000 {
		s.renderError(c, apperr.Forbidden("Invalid or expired signature"))
		c.Abort()
	}
}

func (s *Server) satisfy(c *gin.Context, req openapi3.SecurityRequirement) (auth.User, string, error) {
	var user auth.User
	var callerTok string
	var kosyncUserRequired string
	var refunds []func()
	ctx := c.Request.Context()
	for scheme, scopes := range req {
		var u auth.User
		var err error
		switch scheme {
		case "bearerAuth":
			token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
			if !ok {
				token, ok = strings.CutPrefix(c.GetHeader("Authorization"), "bearer ")
			}
			token = strings.TrimSpace(token)
			if !ok || token == "" {
				return user, "", apperr.Unauthorized("Not authenticated")
			}
			u, err = s.Auth.VerifyAccess(ctx, token)
			if err == nil {
				callerTok = token
			}
		case "accessTokenQuery":
			token := strings.TrimSpace(c.Query("access_token"))
			if token == "" {
				return user, "", apperr.Unauthorized("Not authenticated")
			}
			u, err = s.Auth.VerifyAccess(ctx, token)
			if err == nil {
				callerTok = token
			}
		case "kosyncKey":
			rawKey := strings.TrimSpace(c.GetHeader("x-auth-key"))
			if rawKey == "" {
				return user, "", apperr.Unauthorized("Unauthorized")
			}
			ipKey := "kosync:ip:" + c.ClientIP()
			keyBucket := "kosync:key:" + shortHashKey(rawKey)
			userHeader := strings.ToLower(strings.TrimSpace(c.GetHeader("x-auth-user")))
			if c.FullPath() == "/kosync/users/auth" {
				if retryAfter, ok := s.authLimiter.allowTwo(ipKey, 15, 2*time.Second, "kosync:user:"+shortHashKey(userHeader), 10, 3*time.Second); !ok {
					return user, "", rateLimitedError(retryAfter)
				}
			} else {
				retryAfter, refund, ok := s.authLimiter.reserveTwo(ipKey, 30, 5*time.Second, keyBucket, 20, 5*time.Second)
				if !ok {
					return user, "", rateLimitedError(retryAfter)
				}
				refunds = append(refunds, refund)
			}
			u, err = s.Auth.UserByDeviceKeyMD5(ctx, rawKey)
		case "kosyncUser":
			name := strings.TrimSpace(c.GetHeader("x-auth-user"))
			if name == "" || strings.Contains(name, ":") {
				return user, "", apperr.Unauthorized("Unauthorized")
			}
			kosyncUserRequired = name
			continue
		case "basicAuth":
			name, pass, ok := c.Request.BasicAuth()
			if !ok {
				return user, "", apperr.Unauthorized("credentials required")
			}
			ipKey := "basic:ip:" + c.ClientIP()
			acctKey := "basic:acct:" + shortHashKey(strings.ToLower(strings.TrimSpace(name)))
			retryAfter, refund, ok := s.authLimiter.reserveTwo(ipKey, 30, 5*time.Second, acctKey, 20, 5*time.Second)
			if !ok {
				return user, "", rateLimitedError(retryAfter)
			}
			refunds = append(refunds, refund)
			u, err = s.Auth.Basic(ctx, name, pass)
		default:
			return user, "", apperr.Unauthorized("unsupported security scheme " + scheme)
		}
		if err != nil {
			return user, "", err
		}
		if slices.Contains(scopes, "admin") && !u.IsAdmin {
			return user, "", apperr.Forbidden("admin only")
		}
		if user.ID != "" && user.ID != u.ID {
			return user, "", apperr.Unauthorized("credentials disagree")
		}
		user = u
	}
	if user.ID == "" {
		return user, "", apperr.Unauthorized("Not authenticated")
	}
	if kosyncUserRequired != "" && !strings.EqualFold(user.Username, kosyncUserRequired) {
		return auth.User{}, "", apperr.Unauthorized("Unauthorized")
	}
	for _, rf := range refunds {
		rf()
	}
	return user, callerTok, nil
}

// currentUser is the authenticated user of a request (set by authenticate).
func currentUser(ctx context.Context) auth.User {
	if c, ok := ctx.(*gin.Context); ok {
		if v, ok := c.Get(userKey); ok {
			return v.(auth.User)
		}
	}
	return auth.User{}
}

// rc is the request's own context for service calls. *gin.Context is pooled and reused once the handler
// returns, so it must never escape into database/sql or HTTP clients that may still hold it.
func rc(ctx context.Context) context.Context {
	if c, ok := ctx.(*gin.Context); ok {
		return c.Request.Context()
	}
	return ctx
}

func ginCtx(ctx context.Context) *gin.Context {
	c, _ := ctx.(*gin.Context)
	return c
}

// baseURL is the external origin for absolute links: BOOKROOM_PUBLIC_URL, else the request's scheme and host.
// X-Forwarded-Proto and X-Forwarded-Host are honored only when BOOKROOM_TRUSTED_PROXIES includes the peer IP
// and the forwarded host is a valid hostname[:port].
func (s *Server) baseURL(ctx context.Context) string {
	if s.Cfg.PublicURL != "" {
		return s.Cfg.PublicURL
	}
	c := ginCtx(ctx)
	if c == nil {
		return ""
	}
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	host := c.Request.Host
	if s.fromTrustedProxy(c.Request.RemoteAddr) {
		if p := firstForwardedProto(c.GetHeader("X-Forwarded-Proto")); p != "" {
			scheme = p
		}
		if h := strings.TrimSpace(c.GetHeader("X-Forwarded-Host")); validForwardedHost(h) {
			host = h
		}
	}
	return scheme + "://" + host
}

func (s *Server) fromTrustedProxy(remoteAddr string) bool {
	if len(s.trustedProxies) == 0 {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range s.trustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// validForwardedHost accepts a single hostname[:port], IPv4[:port], or [IPv6][:port].
func validForwardedHost(h string) bool {
	if h == "" || len(h) > 255 || strings.ContainsAny(h, "/\\ \t\r\n@?#,") {
		return false
	}
	host := h
	if strings.HasPrefix(h, "[") {
		if hOnly, port, err := net.SplitHostPort(h); err == nil {
			if !validPort(port) {
				return false
			}
			host = hOnly
		} else {
			if !strings.HasSuffix(h, "]") {
				return false
			}
			host = h[1 : len(h)-1]
		}
		_, err := netip.ParseAddr(host)
		return err == nil
	}
	if strings.Contains(h, ":") {
		hOnly, port, err := net.SplitHostPort(h)
		if err != nil || !validPort(port) {
			return false
		}
		host = hOnly
	}
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// ── Log redaction (SEC-002, F-28) ──
//
// Request logs must never carry credentials: signed capability tokens live in the URL path
// (/api/storage/objects/<jwt>), access tokens ride in the query, and error strings can embed
// upstream URLs. The handler below rewrites path/query/params/referer and any err/url attribute
// before the record reaches the real handler.

type redactQueryHandler struct {
	next slog.Handler
}

func (h redactQueryHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h redactQueryHandler) Handle(ctx context.Context, r slog.Record) error {
	clone := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clone.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, clone)
}

func (h redactQueryHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = redactAttr(a)
	}
	return redactQueryHandler{next: h.next.WithAttrs(redacted)}
}

func (h redactQueryHandler) WithGroup(name string) slog.Handler {
	return redactQueryHandler{next: h.next.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		rewritten := make([]slog.Attr, len(attrs))
		for i, sub := range attrs {
			rewritten[i] = redactAttr(sub)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(rewritten...)}
	}
	switch strings.ToLower(a.Key) {
	case "path", "route":
		return slog.String(a.Key, redactPath(a.Value.String()))
	case "query":
		return slog.String(a.Key, redactRawQuery(a.Value.String()))
	case "referer", "referrer", "url":
		return slog.String(a.Key, redactURL(a.Value.String()))
	case "params":
		if m, ok := a.Value.Any().(map[string]string); ok {
			out := make(map[string]string, len(m))
			for k, v := range m {
				if isSensitiveKey(k) || looksLikeToken(v) {
					out[k] = "[REDACTED]"
				} else {
					out[k] = v
				}
			}
			return slog.Any(a.Key, out)
		}
		return a
	case "err", "error", "panic":
		return slog.String(a.Key, redactSensitiveText(a.Value.String()))
	case "authorization", "cookie", "password", "token", "access_token", "refresh_token",
		"x-auth-key", "apikey", "secret":
		return slog.String(a.Key, "[REDACTED]")
	}
	return a
}

func isSensitiveKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "token", "access_token", "refresh_token", "auth", "authorization", "cookie",
		"password", "secret", "key", "x-auth-key", "apikey", "api_key", "headers", "signature", "sig":
		return true
	}
	return false
}

// looksLikeToken reports whether a path segment or param value is a credential-shaped string: a
// JWT, or a long high-entropy base64url/hex run. Book hashes (32 hex) and UUIDs stay readable.
func looksLikeToken(v string) bool {
	if len(v) >= 40 && strings.Count(v, ".") == 2 {
		return true // JWT-shaped
	}
	if len(v) < 48 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~') {
			return false
		}
	}
	return true
}

// redactPath masks credential segments of a URL path, keeping the route shape for debugging.
// Unescapes segments and ignores duplicate slashes so percent-encoded or double-slashed
// /api/storage/objects/<token> and /api/v1/audio/stream/<token> paths are always masked (S1-12).
func redactPath(p string) string {
	if p == "" {
		return p
	}
	segs := strings.Split(p, "/")
	var nonEmpty []string
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		dec := seg
		if u, err := url.PathUnescape(seg); err == nil {
			dec = u
		}
		low := strings.ToLower(dec)
		n := len(nonEmpty)
		isStorageObjTok := n >= 3 && nonEmpty[n-3] == "api" && nonEmpty[n-2] == "storage" && nonEmpty[n-1] == "objects"
		isAudioStreamTok := n >= 4 && nonEmpty[n-4] == "api" && nonEmpty[n-3] == "v1" && nonEmpty[n-2] == "audio" && nonEmpty[n-1] == "stream"
		if isStorageObjTok || isAudioStreamTok || looksLikeToken(dec) {
			segs[i] = "[REDACTED]"
		}
		nonEmpty = append(nonEmpty, low)
	}
	return strings.Join(segs, "/")
}

func redactURL(raw string) string {
	if raw == "" {
		return ""
	}
	base, q, ok := strings.Cut(raw, "?")
	base = redactPath(base)
	if !ok {
		return base
	}
	return base + "?" + redactRawQuery(q)
}

// redactRawQuery keeps only whitelisted harmless values; every other value is masked, so new
// token-bearing parameters are safe by default (F-28).
func redactRawQuery(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		k, v, hasEq := strings.Cut(part, "=")
		if !hasEq {
			continue
		}
		decKey, err := url.QueryUnescape(k)
		if err != nil {
			decKey = k
		}
		if !queryValueLoggable(strings.ToLower(strings.TrimSpace(decKey)), v) {
			parts[i] = k + "=[REDACTED]"
		}
	}
	return strings.Join(parts, "&")
}

func queryValueLoggable(key, value string) bool {
	switch key {
	case "limit", "offset", "page", "per_page", "v", "version", "format", "sort", "order", "grant_type", "scope":
	default:
		return false
	}
	if len(value) > 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ',') {
			return false
		}
	}
	return true
}

var (
	jwtLikeRe     = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	storageObjRe  = regexp.MustCompile(`/api/+storage/+objects/+[^/\s"'?]+`)
	audioStreamRe = regexp.MustCompile(`/api/+v1/+audio/+stream/+[^/\s"'?]+`)
	bearerRe      = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]+=*`)
	basicAuthRe   = regexp.MustCompile(`(?i)\bbasic\s+[A-Za-z0-9+/=._-]+`)
	xAuthKeyRe    = regexp.MustCompile(`(?i)(x-auth-key\s*[:=]\s*)[^\s"',;]+`)
	querySecretRe = regexp.MustCompile(`(?i)(access_token|refresh_token|token|password|secret|api_?key|signature)=[^&\s"']+`)
)

// redactSensitiveText scrubs credential-shaped substrings from free-form log text (errors/panics).
func redactSensitiveText(msg string) string {
	msg = jwtLikeRe.ReplaceAllString(msg, "[REDACTED]")
	msg = storageObjRe.ReplaceAllString(msg, "/api/storage/objects/[REDACTED]")
	msg = audioStreamRe.ReplaceAllString(msg, "/api/v1/audio/stream/[REDACTED]")
	msg = bearerRe.ReplaceAllString(msg, "Bearer [REDACTED]")
	msg = basicAuthRe.ReplaceAllString(msg, "Basic [REDACTED]")
	msg = xAuthKeyRe.ReplaceAllString(msg, "${1}[REDACTED]")
	msg = querySecretRe.ReplaceAllString(msg, "$1=[REDACTED]")
	return msg
}

// ── Token-bucket auth rate limiter (SEC-004, SRV-HTTP-009, SRV-SYNC-009, F-02/F-31) ──
//
// Sharded so one hot key cannot serialize all authentication, LRU-evicted in O(1) instead of a
// full-table scan under a global lock, and key-length capped so an attacker-controlled username
// can never become a megabyte-sized map key. Buckets that are currently penalized (tokens below
// capacity) are never evicted to make room: churning fresh keys cannot reset a victim's bucket.

type tokenBucket struct {
	key      string
	tokens   float64
	capacity float64
	lastFill time.Time
	lastSeen time.Time
	elem     *list.Element
}

const (
	authLimiterMaxEntries = 16384
	authLimiterShards     = 64
	authLimiterSweepEvery = time.Minute
	authLimiterStaleAfter = 15 * time.Minute
	authLimiterMaxKeyLen  = 96
)

type authLimiterShard struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	lru     *list.List // front = most recently used; Value is *tokenBucket
}

type authRateLimiter struct {
	shards    [authLimiterShards]authLimiterShard
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

func newAuthRateLimiter() *authRateLimiter {
	l := &authRateLimiter{stopCh: make(chan struct{}), doneCh: make(chan struct{})}
	for i := range l.shards {
		l.shards[i].buckets = make(map[string]*tokenBucket)
		l.shards[i].lru = list.New()
	}
	go l.sweepLoop()
	return l
}

func (l *authRateLimiter) Close() {
	if l == nil {
		return
	}
	l.closeOnce.Do(func() {
		close(l.stopCh)
		<-l.doneCh
	})
}

func (l *authRateLimiter) sweepLoop() {
	defer close(l.doneCh)
	ticker := time.NewTicker(authLimiterSweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case now := <-ticker.C:
			for i := range l.shards {
				sh := &l.shards[i]
				sh.mu.Lock()
				for k, b := range sh.buckets {
					if now.Sub(b.lastSeen) > authLimiterStaleAfter {
						sh.lru.Remove(b.elem)
						delete(sh.buckets, k)
					}
				}
				sh.mu.Unlock()
			}
		}
	}
}

// normalizeLimiterKey bounds key bytes regardless of caller discipline (F-02).
func normalizeLimiterKey(k string) string {
	if len(k) <= authLimiterMaxKeyLen {
		return k
	}
	prefix := k
	if i := strings.LastIndex(k, ":"); i >= 0 && i < 32 {
		prefix = k[:i+1]
	} else {
		prefix = ""
	}
	return prefix + shortHashKey(k)
}

func (l *authRateLimiter) shardIndex(k string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k))
	return int(h.Sum32() % authLimiterShards)
}

// lockTwo locks the shards for two normalized keys in index order and returns the unlock func.
func (l *authRateLimiter) lockTwo(k1, k2 string) func() {
	i, j := l.shardIndex(k1), l.shardIndex(k2)
	if i == j {
		l.shards[i].mu.Lock()
		return l.shards[i].mu.Unlock
	}
	if i > j {
		i, j = j, i
	}
	l.shards[i].mu.Lock()
	l.shards[j].mu.Lock()
	return func() {
		l.shards[j].mu.Unlock()
		l.shards[i].mu.Unlock()
	}
}

// bucketLocked returns the bucket for a normalized key; the caller holds the shard lock. It
// returns nil when create is false and no bucket exists, or when the shard is full of penalized
// buckets and no idle bucket can be evicted.
func (l *authRateLimiter) bucketLocked(k string, capacity float64, refill time.Duration, now time.Time, create bool) *tokenBucket {
	sh := &l.shards[l.shardIndex(k)]
	if b, ok := sh.buckets[k]; ok {
		refillBucket(b, capacity, refill, now)
		b.capacity = capacity
		b.lastSeen = now
		sh.lru.MoveToFront(b.elem)
		return b
	}
	if !create {
		return nil
	}
	perShard := authLimiterMaxEntries / authLimiterShards
	if len(sh.buckets) >= perShard && !sh.evictIdleLocked(now) {
		return nil
	}
	b := &tokenBucket{key: k, tokens: capacity, capacity: capacity, lastFill: now, lastSeen: now}
	b.elem = sh.lru.PushFront(b)
	sh.buckets[k] = b
	return b
}

// evictIdleLocked removes the least-recently-used bucket that is not currently penalized. The scan
// from the LRU tail is bounded, so admission stays O(1)-ish even under churn.
func (sh *authLimiterShard) evictIdleLocked(now time.Time) bool {
	checked := 0
	for e := sh.lru.Back(); e != nil && checked < 32; e = e.Prev() {
		checked++
		b := e.Value.(*tokenBucket)
		if b.tokens >= b.capacity-0.001 || now.Sub(b.lastSeen) > authLimiterStaleAfter {
			sh.lru.Remove(e)
			delete(sh.buckets, b.key)
			return true
		}
	}
	return false
}

func (l *authRateLimiter) adjust(k string, capacity float64, refill time.Duration, delta float64) {
	k = normalizeLimiterKey(k)
	sh := &l.shards[l.shardIndex(k)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	b := l.bucketLocked(k, capacity, refill, time.Now(), delta < 0)
	if b == nil {
		return
	}
	b.tokens = min(capacity, max(0, b.tokens+delta))
}

// allowTwo consumes one token from both buckets or neither, atomically. The second bucket is not
// created when the first already denies, so a rate-limited IP cannot mint account buckets (F-02).
func (l *authRateLimiter) allowTwo(k1 string, cap1 float64, refill1 time.Duration, k2 string, cap2 float64, refill2 time.Duration) (int, bool) {
	k1, k2 = normalizeLimiterKey(k1), normalizeLimiterKey(k2)
	unlock := l.lockTwo(k1, k2)
	defer unlock()
	now := time.Now()
	b1 := l.bucketLocked(k1, cap1, refill1, now, true)
	if b1 == nil {
		return 5, false
	}
	if b1.tokens < 1 {
		return retrySecondsForTokens(b1.tokens, refill1), false
	}
	b2 := l.bucketLocked(k2, cap2, refill2, now, true)
	if b2 == nil {
		return 5, false
	}
	if b2.tokens < 1 {
		return retrySecondsForTokens(b2.tokens, refill2), false
	}
	b1.tokens--
	b2.tokens--
	return 0, true
}

// reserveTwo pre-consumes both buckets and returns a refund for the success path. Unlike the old
// peek-then-penalize, concurrent failures cannot all slip past an empty bucket check (F-31):
// every in-flight attempt holds a token, and only success gives it back.
func (l *authRateLimiter) reserveTwo(k1 string, cap1 float64, refill1 time.Duration, k2 string, cap2 float64, refill2 time.Duration) (int, func(), bool) {
	retry, ok := l.allowTwo(k1, cap1, refill1, k2, cap2, refill2)
	if !ok {
		return retry, nil, false
	}
	var once sync.Once
	return 0, func() {
		once.Do(func() {
			l.adjust(k1, cap1, refill1, 1)
			l.adjust(k2, cap2, refill2, 1)
		})
	}, true
}

// checkTwo reports whether both buckets currently hold a token, without creating buckets or
// consuming. Used before credential checks whose failures are penalized afterwards.
func (l *authRateLimiter) checkTwo(k1 string, cap1 float64, refill1 time.Duration, k2 string, cap2 float64, refill2 time.Duration) (int, bool) {
	k1, k2 = normalizeLimiterKey(k1), normalizeLimiterKey(k2)
	unlock := l.lockTwo(k1, k2)
	defer unlock()
	now := time.Now()
	if b := l.bucketLocked(k1, cap1, refill1, now, false); b != nil && b.tokens < 1 {
		return retrySecondsForTokens(b.tokens, refill1), false
	}
	if b := l.bucketLocked(k2, cap2, refill2, now, false); b != nil && b.tokens < 1 {
		return retrySecondsForTokens(b.tokens, refill2), false
	}
	return 0, true
}

// size returns the total number of live buckets across shards (tests/metrics).
func (l *authRateLimiter) size() int {
	n := 0
	for i := range l.shards {
		l.shards[i].mu.Lock()
		n += len(l.shards[i].buckets)
		l.shards[i].mu.Unlock()
	}
	return n
}

// peekTwo is kept for callers that only need admission state; it creates buckets like the old
// implementation but consumes nothing. Credential paths use reserveTwo instead (F-31).
func (l *authRateLimiter) peekTwo(k1 string, cap1 float64, refill1 time.Duration, k2 string, cap2 float64, refill2 time.Duration) (int, bool) {
	k1, k2 = normalizeLimiterKey(k1), normalizeLimiterKey(k2)
	unlock := l.lockTwo(k1, k2)
	defer unlock()
	now := time.Now()
	b1 := l.bucketLocked(k1, cap1, refill1, now, true)
	b2 := l.bucketLocked(k2, cap2, refill2, now, true)
	if b1 == nil || b2 == nil {
		return 5, false
	}
	if b1.tokens < 1 {
		return retrySecondsForTokens(b1.tokens, refill1), false
	}
	if b2.tokens < 1 {
		return retrySecondsForTokens(b2.tokens, refill2), false
	}
	return 0, true
}

func (l *authRateLimiter) penalize(k string, capacity float64, refill time.Duration) {
	l.adjust(k, capacity, refill, -1)
}

func retrySecondsForTokens(tokens float64, refill time.Duration) int {
	if tokens >= 1 || refill <= 0 {
		return 0
	}
	need := 1 - tokens
	secs := int((need * refill.Seconds()) + 0.999)
	return max(1, secs)
}

func refillBucket(b *tokenBucket, capacity float64, refill time.Duration, now time.Time) {
	if refill <= 0 {
		return
	}
	elapsed := now.Sub(b.lastFill)
	if elapsed <= 0 {
		return
	}
	b.tokens = min(capacity, b.tokens+elapsed.Seconds()/refill.Seconds())
	b.lastFill = now
}

func shortHashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func rateLimitedError(retryAfterSecs int) *apperr.Error {
	ae := apperr.New(http.StatusTooManyRequests, "rate-limited", "too many authentication attempts")
	ae.Header = http.Header{"Retry-After": {strconv.Itoa(max(1, retryAfterSecs))}}
	return ae
}
