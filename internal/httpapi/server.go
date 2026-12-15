// Package httpapi implements the generated api.StrictServerInterface: thin handlers that translate between the
// OpenAPI types and the services, plus the Gin engine, spec-driven authentication and error rendering.
package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/gin-contrib/cors"
	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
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
	spec           *openapi3.T
	openapiJSON    []byte
	trustedProxies []netip.Prefix
	security       map[string]openapi3.SecurityRequirements // "METHOD /gin/:path" -> requirements
	importGroup    singleflight.Group
	importMu       sync.Mutex
	importWaiters  map[string]*importCallWaiter
	kindsGroup     singleflight.Group
	authLimiter    *authRateLimiter
	kindsCache     exploreKindsCache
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
	s := &Server{
		Deps: d, spec: spec, openapiJSON: openapiJSON, trustedProxies: proxies,
		security: map[string]openapi3.SecurityRequirements{}, authLimiter: newAuthRateLimiter(),
		importWaiters: map[string]*importCallWaiter{},
	}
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
	if s.Cfg != nil && len(s.Cfg.TrustedProxies) > 0 {
		_ = r.SetTrustedProxies(s.Cfg.TrustedProxies)
	} else {
		_ = r.SetTrustedProxies(nil)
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
		Filters: []sloggin.Filter{sloggin.IgnorePath("/healthz")},
	}), restoreResponseUnwrap)
	r.Use(cors.New(s.corsConfig()), s.authenticate, s.limitBody, s.validator())
	strict := api.NewStrictHandlerWithOptions(s, nil, api.StrictGinServerOptions{
		RequestErrorHandlerFunc: func(c *gin.Context, err error) {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				s.renderError(c, apperr.TooLarge("request body too large"))
				return
			}
			s.renderError(c, apperr.BadRequest(truncateErrorDetail(err.Error(), maxErrorDetailBytes)))
		},
		HandlerErrorFunc: s.renderError,
		ResponseErrorHandlerFunc: func(c *gin.Context, err error) {
			s.Log.Warn("response write failed", "path", c.Request.URL.Path, "err", err)
		},
	})
	api.RegisterHandlersWithOptions(r, strict, api.GinServerOptions{
		ErrorHandler: func(c *gin.Context, err error, status int) {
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
	// Pure API server: BOOKROOM_WEB_DIR static hosting removed (Web runs in standalone Next.js container).
	return r
}

func (s *Server) importFetcher() *ImportFetcher {
	if s.ImportFetcher != nil {
		return s.ImportFetcher
	}
	return NewImportFetcher(ImportFetchOptions{})
}

func (s *Server) corsConfig() cors.Config {
	c := cors.Config{
		AllowMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"},
		AllowHeaders: []string{"Authorization", "Content-Type", "Accept", "Range", "apikey", "x-auth-user", "x-auth-key",
			"x-notion-token", "X-Upstream-Authorization", "X-Request-ID"},
		ExposeHeaders: []string{"Content-Length", "Content-Range", "Content-Disposition", "ETag", "X-Content-Length",
			"X-Proxy-Upstream-Status", "Retry-After", "RateLimit", "RateLimit-Policy", "X-Request-ID"},
		MaxAge: 12 * time.Hour,
	}
	if slices.Contains(s.Cfg.CORSOrigins, "*") || len(s.Cfg.CORSOrigins) == 0 {
		c.AllowAllOrigins = true
	} else {
		c.AllowOrigins = s.Cfg.CORSOrigins
	}
	return c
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

// limitBody bounds request bodies: uploads up to the configured maximum, everything else to 32 MiB
// (Readest pushes up to ~8 MB of books in one sync).
func (s *Server) limitBody(c *gin.Context) {
	cp := canonicalPath(c)
	isUpload := strings.HasPrefix(cp, "/api/storage/objects/") || isBookUpload(c.Request.Method, cp)
	isLongOp := isUpload || cp == "/api/v1/books/import" || cp == "/api/v1/discover/search" || cp == "/api/v1/discover/import" ||
		cp == "/api/v1/works/:workId/check-update" || cp == "/api/v1/works/:workId/rescrape" ||
		cp == "/api/v1/legado/rule-subs/:subId/refresh" ||
		cp == "/api/v1/legado/sources/check" ||
		isBookDownload(c.Request.Method, cp)
	if isLongOp {
		rc := http.NewResponseController(c.Writer)
		_ = rc.SetReadDeadline(time.Now().Add(30 * time.Minute))
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Minute))
	}
	if c.Request.Body != nil {
		limit := int64(32 << 20)
		if isUpload {
			limit = s.Cfg.MaxUpload + 1<<20
		}
		flag := &atomic.Bool{}
		c.Set(maxBytesCtxKey, flag)
		c.Request.Body = &trackedMaxBytesReader{
			rc:       http.MaxBytesReader(c.Writer, c.Request.Body, limit),
			tooLarge: flag,
		}
	}
	c.Next()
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
		if !strings.HasPrefix(cp, "/api/v1/") ||
			strings.HasPrefix(cp, "/api/v1/search-sources/") ||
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
			s.Log.Error("panic", "path", c.Request.URL.Path, "panic", r)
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
		return
	}
	reqs := s.security[c.Request.Method+" "+fp]
	if len(reqs) == 0 {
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

func (s *Server) satisfy(c *gin.Context, req openapi3.SecurityRequirement) (auth.User, string, error) {
	var user auth.User
	var callerTok string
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
				if retryAfter, ok := s.authLimiter.allowTwo(ipKey, 15, 2*time.Second, "kosync:user:"+userHeader, 10, 3*time.Second); !ok {
					return user, "", rateLimitedError(retryAfter)
				}
			} else if retryAfter, ok := s.authLimiter.peekTwo(ipKey, 12, 5*time.Second, keyBucket, 8, 5*time.Second); !ok {
				return user, "", rateLimitedError(retryAfter)
			}
			u, err = s.Auth.UserByDeviceKeyMD5(ctx, rawKey)
			if err != nil {
				s.authLimiter.penalize(ipKey, 12, 5*time.Second)
				s.authLimiter.penalize(keyBucket, 8, 5*time.Second)
			}
		case "kosyncUser":
			if name := c.GetHeader("x-auth-user"); name == "" || strings.Contains(name, ":") {
				return user, "", apperr.Unauthorized("Unauthorized")
			}
			continue
		case "basicAuth":
			name, pass, ok := c.Request.BasicAuth()
			if !ok {
				return user, "", apperr.Unauthorized("credentials required")
			}
			ipKey := "basic:ip:" + c.ClientIP()
			acctKey := "basic:acct:" + strings.ToLower(strings.TrimSpace(name))
			if retryAfter, ok := s.authLimiter.peekTwo(ipKey, 12, 5*time.Second, acctKey, 8, 5*time.Second); !ok {
				return user, "", rateLimitedError(retryAfter)
			}
			u, err = s.Auth.Basic(ctx, name, pass)
			if err != nil {
				s.authLimiter.penalize(ipKey, 12, 5*time.Second)
				s.authLimiter.penalize(acctKey, 8, 5*time.Second)
			}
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
		if p := strings.ToLower(strings.TrimSpace(c.GetHeader("X-Forwarded-Proto"))); p == "https" || p == "http" {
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

// ── Log query redaction (SEC-002) ──

type redactQueryHandler struct {
	next slog.Handler
}

func (h redactQueryHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h redactQueryHandler) Handle(ctx context.Context, r slog.Record) error {
	clone := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "request" && a.Value.Kind() == slog.KindGroup {
			attrs := a.Value.Group()
			rewritten := make([]slog.Attr, len(attrs))
			for i, sub := range attrs {
				switch sub.Key {
				case "query":
					rewritten[i] = slog.String("query", redactRawQuery(sub.Value.String()))
				case "referer":
					rewritten[i] = slog.String("referer", redactURLQuery(sub.Value.String()))
				default:
					rewritten[i] = sub
				}
			}
			clone.AddAttrs(slog.Attr{Key: "request", Value: slog.GroupValue(rewritten...)})
			return true
		}
		clone.AddAttrs(a)
		return true
	})
	return h.next.Handle(ctx, clone)
}

func (h redactQueryHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return redactQueryHandler{next: h.next.WithAttrs(attrs)}
}

func (h redactQueryHandler) WithGroup(name string) slog.Handler {
	return redactQueryHandler{next: h.next.WithGroup(name)}
}

func redactURLQuery(raw string) string {
	if raw == "" {
		return ""
	}
	base, q, ok := strings.Cut(raw, "?")
	if !ok {
		return raw
	}
	return base + "?" + redactRawQuery(q)
}

func redactRawQuery(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		k, _, hasEq := strings.Cut(part, "=")
		decKey, err := url.QueryUnescape(k)
		if err != nil {
			decKey = k
		}
		switch strings.ToLower(strings.TrimSpace(decKey)) {
		case "access_token", "refresh_token", "auth", "headers":
			if hasEq {
				parts[i] = k + "=[REDACTED]"
			}
		}
	}
	return strings.Join(parts, "&")
}

// ── Token-bucket auth rate limiter (SEC-004, SRV-HTTP-009, SRV-SYNC-009) ──

type tokenBucket struct {
	tokens   float64
	lastFill time.Time
	lastSeen time.Time
}

const (
	authLimiterMaxEntries = 16384
	authLimiterSweepEvery = time.Minute
	authLimiterStaleAfter = 15 * time.Minute
)

type authRateLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*tokenBucket
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

func newAuthRateLimiter() *authRateLimiter {
	l := &authRateLimiter{
		buckets: make(map[string]*tokenBucket),
		stopCh:  make(chan struct{}), doneCh: make(chan struct{}),
	}
	go l.sweepLoop()
	runtime.SetFinalizer(l, func(l *authRateLimiter) { l.Close() })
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
			l.mu.Lock()
			l.sweepLocked(now)
			l.mu.Unlock()
		}
	}
}

func (l *authRateLimiter) allowTwo(k1 string, cap1 float64, refill1 time.Duration, k2 string, cap2 float64, refill2 time.Duration) (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b1 := l.getLocked(k1, cap1, refill1, now)
	b2 := l.getLocked(k2, cap2, refill2, now)
	if b1.tokens < 1 || b2.tokens < 1 {
		return max(retrySecondsFor(b1, refill1), retrySecondsFor(b2, refill2)), false
	}
	b1.tokens -= 1
	b2.tokens -= 1
	return 0, true
}

func (l *authRateLimiter) peekTwo(k1 string, cap1 float64, refill1 time.Duration, k2 string, cap2 float64, refill2 time.Duration) (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b1 := l.getLocked(k1, cap1, refill1, now)
	b2 := l.getLocked(k2, cap2, refill2, now)
	if b1.tokens < 1 || b2.tokens < 1 {
		return max(retrySecondsFor(b1, refill1), retrySecondsFor(b2, refill2)), false
	}
	return 0, true
}

func (l *authRateLimiter) penalize(k string, capacity float64, refill time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b := l.getLocked(k, capacity, refill, now)
	if b.tokens >= 1 {
		b.tokens -= 1
	} else {
		b.tokens = 0
	}
}

func (l *authRateLimiter) getLocked(k string, capacity float64, refill time.Duration, now time.Time) *tokenBucket {
	b, ok := l.buckets[k]
	if !ok {
		if len(l.buckets) >= authLimiterMaxEntries {
			l.evictOldestLocked()
		}
		b = &tokenBucket{tokens: capacity, lastFill: now, lastSeen: now}
		l.buckets[k] = b
		return b
	}
	refillBucket(b, capacity, refill, now)
	b.lastSeen = now
	return b
}

func retrySecondsFor(b *tokenBucket, refill time.Duration) int {
	if b.tokens >= 1 || refill <= 0 {
		return 0
	}
	need := 1 - b.tokens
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

func (l *authRateLimiter) sweepLocked(now time.Time) {
	for k, b := range l.buckets {
		if now.Sub(b.lastSeen) > authLimiterStaleAfter {
			delete(l.buckets, k)
		}
	}
}

func (l *authRateLimiter) evictOldestLocked() {
	var (
		oldestKey  string
		oldestSeen time.Time
	)
	for k, b := range l.buckets {
		if oldestKey == "" || b.lastSeen.Before(oldestSeen) {
			oldestKey = k
			oldestSeen = b.lastSeen
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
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
