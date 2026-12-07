// Package httpapi implements the generated api.StrictServerInterface: thin handlers that translate between the
// OpenAPI types and the services, plus the Gin engine, spec-driven authentication and error rendering.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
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
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/proxy"
	"bookroom/internal/readest"
	"bookroom/internal/scrape"
	"bookroom/internal/stats"
	"bookroom/internal/store"
)

// Deps are the services the handlers call.
type Deps struct {
	Cfg        *config.Config
	Store      *store.Store
	Auth       *auth.Service
	Lib        *library.Service
	Sync       *readest.Sync
	Storage    *readest.Storage
	Replicas   *readest.Replicas
	Vocabulary *readest.Vocabulary
	Kosync     *kosync.Service
	OPDS       *opds.Catalog
	Stats      *stats.Service
	Scrape     *scrape.Service
	Proxy      *proxy.Proxy
	Log        *slog.Logger
	Version    string
}

// Server implements api.StrictServerInterface.
type Server struct {
	Deps
	spec           *openapi3.T
	openapiJSON    []byte
	trustedProxies []netip.Prefix
	security       map[string]openapi3.SecurityRequirements // "METHOD /gin/:path" -> requirements
	importGroup    singleflight.Group
}

var _ api.StrictServerInterface = (*Server)(nil)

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
	s := &Server{
		Deps: d, spec: spec, openapiJSON: openapiJSON, trustedProxies: proxies,
		security: map[string]openapi3.SecurityRequirements{},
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
	// readest.koplugin joins "<supabase_url>/auth/v1/" with "/token", producing "//token".
	r.RemoveExtraSlash = true
	r.Use(s.recovery, requestid.New(), sloggin.NewWithConfig(s.Log, sloggin.Config{
		WithRequestID: true, DefaultLevel: slog.LevelInfo, ClientErrorLevel: slog.LevelWarn, ServerErrorLevel: slog.LevelError,
		Filters: []sloggin.Filter{sloggin.IgnorePath("/healthz")},
	}))
	r.Use(cors.New(s.corsConfig()), s.limitBody, s.validator())
	strict := api.NewStrictHandlerWithOptions(s, nil, api.StrictGinServerOptions{
		RequestErrorHandlerFunc: func(c *gin.Context, err error) { s.renderError(c, apperr.BadRequest(err.Error())) },
		HandlerErrorFunc:        s.renderError,
		ResponseErrorHandlerFunc: func(c *gin.Context, err error) {
			s.Log.Warn("response write failed", "path", c.Request.URL.Path, "err", err)
		},
	})
	api.RegisterHandlersWithOptions(r, strict, api.GinServerOptions{
		Middlewares: []api.MiddlewareFunc{s.authenticate},
		ErrorHandler: func(c *gin.Context, err error, status int) {
			s.renderError(c, apperr.New(status, "bad-request", err.Error()))
		},
	})
	if s.Cfg.WebDir != "" {
		s.serveWeb(r)
	}
	return r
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

// limitBody bounds request bodies: uploads up to the configured maximum, everything else to 32 MiB
// (Readest pushes up to ~8 MB of books in one sync).
func (s *Server) limitBody(c *gin.Context) {
	if c.Request.Body != nil {
		cp := canonicalPath(c)
		limit := int64(32 << 20)
		if strings.HasPrefix(cp, "/api/storage/objects/") || isBookUpload(c.Request.Method, cp) {
			limit = s.Cfg.MaxUpload + 1<<20
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	}
	c.Next()
}

func isBookUpload(method, cp string) bool {
	return method == http.MethodPost && cp == "/api/v1/books"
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
			message = strings.TrimPrefix(message, "error in openapi3filter.RequestError: ")
			s.renderError(c, apperr.New(status, "invalid-request", message))
			c.Abort()
		},
	})
	return func(c *gin.Context) {
		cp := canonicalPath(c)
		if !strings.HasPrefix(cp, "/api/v1/") || isBookUpload(c.Request.Method, cp) || isPutBookCover(c.Request.Method, cp) {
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
	reqs := s.security[c.Request.Method+" "+c.FullPath()]
	if len(reqs) == 0 {
		return
	}
	var lastErr error
	for _, req := range reqs {
		if len(req) == 0 {
			return
		}
		u, err := s.satisfy(c, req)
		if err == nil {
			c.Set(userKey, u)
			return
		}
		lastErr = err
	}
	s.renderError(c, lastErr)
	c.Abort()
}

func (s *Server) satisfy(c *gin.Context, req openapi3.SecurityRequirement) (auth.User, error) {
	var user auth.User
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
			if !ok || token == "" {
				return user, apperr.Unauthorized("Not authenticated")
			}
			u, err = s.Auth.VerifyAccess(ctx, strings.TrimSpace(token))
		case "accessTokenQuery":
			if c.Query("access_token") == "" {
				return user, apperr.Unauthorized("Not authenticated")
			}
			u, err = s.Auth.VerifyAccess(ctx, c.Query("access_token"))
		case "kosyncKey":
			if c.GetHeader("x-auth-key") == "" {
				return user, apperr.Unauthorized("Unauthorized")
			}
			u, err = s.Auth.UserByDeviceKeyMD5(ctx, c.GetHeader("x-auth-key"))
		case "kosyncUser":
			if name := c.GetHeader("x-auth-user"); name == "" || strings.Contains(name, ":") {
				return user, apperr.Unauthorized("Unauthorized")
			}
			continue
		case "basicAuth":
			name, pass, ok := c.Request.BasicAuth()
			if !ok {
				return user, apperr.Unauthorized("credentials required")
			}
			u, err = s.Auth.Basic(ctx, name, pass)
		default:
			return user, apperr.Unauthorized("unsupported security scheme " + scheme)
		}
		if err != nil {
			return user, err
		}
		if slices.Contains(scopes, "admin") && !u.IsAdmin {
			return user, apperr.Forbidden("admin only")
		}
		if user.ID != "" && user.ID != u.ID {
			return user, apperr.Unauthorized("credentials disagree")
		}
		user = u
	}
	if user.ID == "" {
		return user, apperr.Unauthorized("Not authenticated")
	}
	return user, nil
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

// serveWeb serves a static Readest web build. A Next.js export writes each route as `<route>.html`
// (or `<route>/index.html`); other extensionless paths fall back to the root index.html, while a
// missing file with an extension (an image, a script) is a 404 rather than the app shell.
//
// Every file of the build is cross-origin isolated: Readest's in-book and library search runs on a
// Turso WASM thread pool that needs SharedArrayBuffer, which the browser only grants when the page
// and its workers carry COOP same-origin and COEP require-corp. Without them search returns nothing.
func (s *Server) serveWeb(r *gin.Engine) {
	root := s.Cfg.WebDir
	r.NoRoute(func(c *gin.Context) {
		p := canonicalPath(c)
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			s.renderError(c, apperr.NotFound("no such route"))
			return
		}
		if p == "/opds" || strings.HasPrefix(p, "/opds/") ||
			strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/kosync/") || strings.HasPrefix(p, "/auth/v1/") {
			s.renderError(c, apperr.NotFound("no such route"))
			return
		}
		clean := filepath.Join(root, filepath.FromSlash(filepath.Clean("/"+p)))
		c.Header("Cross-Origin-Opener-Policy", "same-origin")
		c.Header("Cross-Origin-Embedder-Policy", "require-corp")
		for _, candidate := range []string{clean, clean + ".html", filepath.Join(clean, "index.html")} {
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				c.File(candidate)
				return
			}
		}
		if path.Ext(p) != "" {
			s.renderError(c, apperr.NotFound("no such file"))
			return
		}
		c.File(filepath.Join(root, "index.html"))
	})
}
