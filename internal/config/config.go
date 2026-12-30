// Package config loads BookRoom settings from BOOKROOM_* environment variables.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config is the complete runtime configuration. Every field maps to one environment variable; see
// docs/operations.md for the table.
type Config struct {
	Addr           string   `env:"ADDR" envDefault:":8080"`
	DataDir        string   `env:"DATA_DIR" envDefault:"./data"`
	PublicURL      string   `env:"PUBLIC_URL"`                       // external base URL for signed links; derived from the request when empty
	TrustedProxies []string `env:"TRUSTED_PROXIES" envSeparator:","` // proxy IPs/CIDRs whose X-Forwarded-Proto/Host headers are trusted

	JWTSecret     string        `env:"JWT_SECRET"`     // generated into DATA_DIR/jwt.key when empty
	StorageSecret string        `env:"STORAGE_SECRET"` // generated into DATA_DIR/storage.key when empty
	AccessTTL     time.Duration `env:"ACCESS_TTL" envDefault:"1h"`
	RefreshTTL    time.Duration `env:"REFRESH_TTL" envDefault:"720h"`
	RefreshGrace  time.Duration `env:"REFRESH_GRACE_WINDOW" envDefault:"60s"`

	AdminUser     string `env:"ADMIN_USER"`     // bootstrap admin created on first start when no user exists
	AdminPassword string `env:"ADMIN_PASSWORD"` // password of the bootstrap admin

	// CORSOrigins is empty by default (same-origin only, F-49). Set explicit origins, or "*" to opt
	// back into allowing every origin.
	CORSOrigins      []string `env:"CORS_ORIGINS" envSeparator:","`
	MaxUpload        int64    `env:"MAX_UPLOAD_BYTES" envDefault:"2147483648"`
	HotCacheMaxBytes int64    `env:"HOT_CACHE_MAX_BYTES" envDefault:"4294967296"`

	// Object storage backend ("local" or "s3"). When "s3", books, covers, and per-user
	// Readest sync objects are stored in S3 while SQLite, secrets, tmp spools, and local
	// thumbnail/hot caches remain under DATA_DIR.
	StorageBackend   string        `env:"STORAGE_BACKEND" envDefault:"local"`
	S3Endpoint       string        `env:"S3_ENDPOINT"`
	S3PublicEndpoint string        `env:"S3_PUBLIC_ENDPOINT"`
	S3Region         string        `env:"S3_REGION" envDefault:"us-east-1"`
	S3Bucket         string        `env:"S3_BUCKET"`
	S3AccessKey      string        `env:"S3_ACCESS_KEY"`
	S3SecretKey      string        `env:"S3_SECRET_KEY"`
	S3PathStyle      bool          `env:"S3_PATH_STYLE" envDefault:"true"`
	S3PresignTTL     time.Duration `env:"S3_PRESIGN_TTL" envDefault:"30m"`
	S3Prefix         string        `env:"S3_PREFIX"`

	// Per-route request body ceilings (F-02/F-52) and the global in-flight body budget. The HTTP
	// layer falls back to these defaults when a Config is built directly with zero values.
	BodyLimitAuthBytes    int64 `env:"BODY_LIMIT_AUTH_BYTES" envDefault:"16384"`
	BodyLimitJSONBytes    int64 `env:"BODY_LIMIT_JSON_BYTES" envDefault:"1048576"`
	BodyLimitSyncBytes    int64 `env:"BODY_LIMIT_SYNC_BYTES" envDefault:"16777216"`
	BodyLimitImportBytes  int64 `env:"BODY_LIMIT_IMPORT_BYTES" envDefault:"33554432"`
	GlobalBodyBudgetBytes int64 `env:"GLOBAL_BODY_BUDGET_BYTES" envDefault:"268435456"`

	// Long-task admission ceilings (foundation contract; enforced by the long-task owners).
	LongTaskGlobalConcurrency  int           `env:"LONG_TASK_GLOBAL_CONCURRENCY" envDefault:"8"`
	LongTaskPerUserConcurrency int           `env:"LONG_TASK_PER_USER_CONCURRENCY" envDefault:"2"`
	LegadoCheckTotalBudget     time.Duration `env:"LEGADO_CHECK_TOTAL_BUDGET" envDefault:"30m"`
	LogLevel                   string        `env:"LOG_LEVEL" envDefault:"info"`
	LogFormat                  string        `env:"LOG_FORMAT" envDefault:"text"`

	TrustedSourceHosts  []string      `env:"TRUSTED_SOURCE_HOSTS" envSeparator:","` // operator-whitelisted internal hosts (e.g. bookroom-search:8080)
	LegadoMemLimitMiB   int           `env:"LEGADO_MEM_LIMIT_MIB" envDefault:"384"`
	LegadoHardRSSMiB    int           `env:"LEGADO_HARD_RSS_MIB" envDefault:"512"`
	ImportHeaderTimeout time.Duration `env:"IMPORT_HEADER_TIMEOUT" envDefault:"120s"`

	// DiscoverImportConcurrency bounds parallel chapter fetches per discover import (clamped 1..64, default 16).
	DiscoverImportConcurrency int `env:"DISCOVER_IMPORT_CONCURRENCY" envDefault:"16"`
	// LegadoMaxConcurrency is the legado-worker in-flight RPC ceiling (clamped 16..64, default 32).
	// A default 16-way import therefore leaves 16 slots for concurrent search/explore/bookInfo.
	LegadoMaxConcurrency int `env:"LEGADO_MAX_CONCURRENCY" envDefault:"32"`
	// LegadoCheckConcurrency bounds concurrent source checks (clamped 1..32, default 16).
	LegadoCheckConcurrency int `env:"LEGADO_CHECK_CONCURRENCY" envDefault:"16"`
	// LegadoCheckHostConcurrency bounds concurrent checks per source host (clamped 1..16, default 3).
	LegadoCheckHostConcurrency int `env:"LEGADO_CHECK_HOST_CONCURRENCY" envDefault:"3"`

	// Discover search fan-out guards.
	DiscoverSearchMaxSources       int           `env:"DISCOVER_SEARCH_MAX_SOURCES" envDefault:"0"`
	DiscoverSearchTimeout          time.Duration `env:"DISCOVER_SEARCH_TIMEOUT" envDefault:"10m"`
	DiscoverSearchPerSourceTimeout time.Duration `env:"DISCOVER_SEARCH_PER_SOURCE_TIMEOUT" envDefault:"30s"`
	DiscoverSearchConcurrency      int           `env:"DISCOVER_SEARCH_CONCURRENCY" envDefault:"16"`

	ScrapeAuto        bool          `env:"SCRAPE_AUTO" envDefault:"true"`
	ScrapeInterval    time.Duration `env:"SCRAPE_INTERVAL" envDefault:"2s"`
	GoogleBooksKey    string        `env:"GOOGLE_BOOKS_KEY"`
	HardcoverToken    string        `env:"HARDCOVER_TOKEN"`
	OpenLibraryEnable bool          `env:"OPENLIBRARY_ENABLED" envDefault:"true"`
	OpenLibraryUA     string        `env:"OPENLIBRARY_CONTACT"` // contact e-mail raises Open Library's limit to 3 req/s
	DoubanEnable      bool          `env:"DOUBAN_ENABLED"`
	XSHEnable         bool          `env:"XIAOSHUOHUB_ENABLED" envDefault:"true"`
	XSHBaseURL        string        `env:"XIAOSHUOHUB_URL" envDefault:"https://api.xiaoshuohub.com"`
	XSHAppKey         string        `env:"XIAOSHUOHUB_APP_KEY"`
	XSHAppSecret      string        `env:"XIAOSHUOHUB_APP_SECRET"`
}

// Load reads the environment and fills derived defaults.
func Load() (*Config, error) {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Prefix: "BOOKROOM_"})
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &cfg, cfg.finish()
}

func (c *Config) finish() error {
	if c.DataDir == "" {
		return errors.New("config: BOOKROOM_DATA_DIR is empty")
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return err
	}
	c.DataDir = abs
	if err := os.MkdirAll(c.DataDir, 0o750); err != nil {
		return fmt.Errorf("config: data dir: %w", err)
	}
	c.PublicURL = strings.TrimRight(strings.TrimSpace(c.PublicURL), "/")
	if c.PublicURL != "" {
		if err := validatePublicURL(c.PublicURL); err != nil {
			return err
		}
	}
	if err := c.normalizeCORSOrigins(); err != nil {
		return err
	}
	if err := c.normalizeTrustedProxies(); err != nil {
		return err
	}
	if err := c.normalizeStorage(); err != nil {
		return err
	}
	c.AccessTTL = clampDuration(c.AccessTTL, time.Hour, time.Minute, 7*24*time.Hour)
	c.RefreshTTL = clampDuration(c.RefreshTTL, 720*time.Hour, time.Hour, 365*24*time.Hour)
	if c.RefreshTTL < c.AccessTTL {
		c.RefreshTTL = c.AccessTTL
	}
	if c.RefreshGrace < 0 {
		c.RefreshGrace = 0
	} else if c.RefreshGrace > 15*time.Minute {
		c.RefreshGrace = 15 * time.Minute
	}
	c.BodyLimitAuthBytes = clampInt64(c.BodyLimitAuthBytes, 16384, 1024, 1<<20)
	c.BodyLimitJSONBytes = clampInt64(c.BodyLimitJSONBytes, 1048576, 16384, 16<<20)
	c.BodyLimitSyncBytes = clampInt64(c.BodyLimitSyncBytes, 16777216, 1<<20, 64<<20)
	c.BodyLimitImportBytes = clampInt64(c.BodyLimitImportBytes, 33554432, 1<<20, 128<<20)
	c.GlobalBodyBudgetBytes = clampInt64(c.GlobalBodyBudgetBytes, 268435456, 16<<20, 4<<30)
	c.LongTaskGlobalConcurrency = clampInt(c.LongTaskGlobalConcurrency, 8, 1, 64)
	c.LongTaskPerUserConcurrency = clampInt(c.LongTaskPerUserConcurrency, 2, 1, 16)
	if c.LongTaskPerUserConcurrency > c.LongTaskGlobalConcurrency {
		c.LongTaskPerUserConcurrency = c.LongTaskGlobalConcurrency
	}
	c.LegadoCheckTotalBudget = clampDuration(c.LegadoCheckTotalBudget, 30*time.Minute, 10*time.Second, 4*time.Hour)
	c.ScrapeInterval = clampDuration(c.ScrapeInterval, 2*time.Second, 100*time.Millisecond, time.Hour)
	c.ImportHeaderTimeout = clampDuration(c.ImportHeaderTimeout, 120*time.Second, time.Second, 10*time.Minute)
	if c.JWTSecret == "" {
		secret, err := loadOrCreateSecret(filepath.Join(c.DataDir, "jwt.key"))
		if err != nil {
			return err
		}
		c.JWTSecret = secret
	}
	if len(c.JWTSecret) < minSecretLen {
		return errors.New("config: BOOKROOM_JWT_SECRET must be at least 32 characters")
	}
	if c.StorageSecret == "" {
		secret, err := loadOrCreateSecret(filepath.Join(c.DataDir, "storage.key"))
		if err != nil {
			return err
		}
		c.StorageSecret = secret
	}
	if len(c.StorageSecret) < minSecretLen {
		return errors.New("config: BOOKROOM_STORAGE_SECRET must be at least 32 characters")
	}
	if c.StorageSecret == c.JWTSecret {
		return errors.New("config: BOOKROOM_STORAGE_SECRET must differ from BOOKROOM_JWT_SECRET")
	}
	if c.MaxUpload <= 0 {
		return errors.New("config: BOOKROOM_MAX_UPLOAD_BYTES must be positive")
	}
	// Cap so MaxUpload+overhead arithmetic in the HTTP layer can never overflow int64 (F-52).
	if c.MaxUpload > maxUploadBytesCap {
		c.MaxUpload = maxUploadBytesCap
	}
	if c.HotCacheMaxBytes < 0 {
		c.HotCacheMaxBytes = 0
	} else if c.HotCacheMaxBytes > 64<<30 {
		c.HotCacheMaxBytes = 64 << 30
	}
	c.DiscoverImportConcurrency = clampInt(c.DiscoverImportConcurrency, defaultDiscoverImportConcurrency, 1, maxDiscoverImportConcurrency)
	c.LegadoMaxConcurrency = clampInt(c.LegadoMaxConcurrency, defaultLegadoMaxConcurrency, minLegadoMaxConcurrency, maxLegadoMaxConcurrency)
	c.LegadoMemLimitMiB = clampInt(c.LegadoMemLimitMiB, defaultLegadoMemLimitMiB, minLegadoMemLimitMiB, maxLegadoMemLimitMiB)
	c.LegadoHardRSSMiB = clampInt(c.LegadoHardRSSMiB, defaultLegadoHardRSSMiB, minLegadoHardRSSMiB, maxLegadoHardRSSMiB)
	if c.LegadoHardRSSMiB <= c.LegadoMemLimitMiB {
		c.LegadoHardRSSMiB = min(maxLegadoHardRSSMiB, c.LegadoMemLimitMiB+128)
	}
	c.LegadoCheckConcurrency = clampInt(c.LegadoCheckConcurrency, defaultLegadoCheckConcurrency, 1, maxLegadoCheckConcurrency)
	c.LegadoCheckHostConcurrency = clampInt(c.LegadoCheckHostConcurrency, defaultLegadoCheckHostConcurrency, 1, maxLegadoCheckHostConcurrency)
	if c.DiscoverSearchMaxSources < 0 {
		c.DiscoverSearchMaxSources = 0
	}
	c.DiscoverSearchTimeout = clampDuration(c.DiscoverSearchTimeout, defaultDiscoverSearchTimeout, time.Second, 2*time.Hour)
	c.DiscoverSearchPerSourceTimeout = clampDuration(c.DiscoverSearchPerSourceTimeout, defaultDiscoverSearchPerSourceTimeout, time.Second, 10*time.Minute)
	c.DiscoverSearchConcurrency = clampInt(c.DiscoverSearchConcurrency, defaultDiscoverSearchConcurrency, 1, maxDiscoverSearchConcurrency)
	return nil
}

const (
	defaultDiscoverImportConcurrency      = 16
	maxDiscoverImportConcurrency          = 64
	defaultLegadoMaxConcurrency           = 32
	minLegadoMaxConcurrency               = 16
	maxLegadoMaxConcurrency               = 64
	defaultLegadoMemLimitMiB              = 384
	minLegadoMemLimitMiB                  = 64
	maxLegadoMemLimitMiB                  = 4096
	defaultLegadoHardRSSMiB               = 512
	minLegadoHardRSSMiB                   = 128
	maxLegadoHardRSSMiB                   = 8192
	defaultLegadoCheckConcurrency         = 16
	maxLegadoCheckConcurrency             = 32
	defaultLegadoCheckHostConcurrency     = 3
	maxLegadoCheckHostConcurrency         = 16
	defaultDiscoverSearchTimeout          = 10 * time.Minute
	defaultDiscoverSearchPerSourceTimeout = 30 * time.Second
	defaultDiscoverSearchConcurrency      = 16
	maxDiscoverSearchConcurrency          = 16
)

// clampInt maps non-positive values to def and otherwise clamps into [lo, hi].
func clampInt(v, def, lo, hi int) int {
	if v <= 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

const maxUploadBytesCap int64 = 16 << 30

// clampInt64 maps non-positive values to def and otherwise clamps into [lo, hi].
func clampInt64(v, def, lo, hi int64) int64 {
	if v <= 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// clampDuration maps non-positive values to def and otherwise clamps into [lo, hi].
func clampDuration(v, def, lo, hi time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func validatePublicURL(raw string) error {
	return validateOriginURL("BOOKROOM_PUBLIC_URL", raw)
}

func validateOriginURL(envName, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("config: %s %q must be an http(s) origin without userinfo, path, query or fragment", envName, raw)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("config: %s %q must not contain control characters", envName, raw)
		}
	}
	return nil
}

func (c *Config) normalizeStorage() error {
	c.StorageBackend = strings.ToLower(strings.TrimSpace(c.StorageBackend))
	if c.StorageBackend == "" {
		c.StorageBackend = "local"
	}
	if c.StorageBackend != "local" && c.StorageBackend != "s3" {
		return fmt.Errorf("config: BOOKROOM_STORAGE_BACKEND %q must be \"local\" or \"s3\"", c.StorageBackend)
	}
	c.S3Endpoint = strings.TrimRight(strings.TrimSpace(c.S3Endpoint), "/")
	c.S3PublicEndpoint = strings.TrimRight(strings.TrimSpace(c.S3PublicEndpoint), "/")
	c.S3Region = strings.TrimSpace(c.S3Region)
	if c.S3Region == "" {
		c.S3Region = "us-east-1"
	}
	c.S3Bucket = strings.TrimSpace(c.S3Bucket)
	c.S3AccessKey = strings.TrimSpace(c.S3AccessKey)
	c.S3SecretKey = strings.TrimSpace(c.S3SecretKey)
	c.S3Prefix = strings.Trim(strings.TrimSpace(c.S3Prefix), "/")
	c.S3PresignTTL = clampDuration(c.S3PresignTTL, 30*time.Minute, time.Minute, 24*time.Hour)

	if c.S3Prefix != "" {
		if strings.ContainsAny(c.S3Prefix, "\\\x00") {
			return fmt.Errorf("config: BOOKROOM_S3_PREFIX %q must not contain backslashes or NUL bytes", c.S3Prefix)
		}
		for _, seg := range strings.Split(c.S3Prefix, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return fmt.Errorf("config: BOOKROOM_S3_PREFIX %q contains invalid path segment", c.S3Prefix)
			}
		}
	}
	if c.StorageBackend != "s3" {
		return nil
	}
	if c.S3Endpoint == "" {
		return errors.New("config: BOOKROOM_S3_ENDPOINT is required when BOOKROOM_STORAGE_BACKEND=s3")
	}
	if err := validateOriginURL("BOOKROOM_S3_ENDPOINT", c.S3Endpoint); err != nil {
		return err
	}
	if c.S3PublicEndpoint == "" {
		c.S3PublicEndpoint = c.S3Endpoint
	} else if err := validateOriginURL("BOOKROOM_S3_PUBLIC_ENDPOINT", c.S3PublicEndpoint); err != nil {
		return err
	}
	if c.S3Bucket == "" || strings.ContainsAny(c.S3Bucket, "/\\ \t\r\n") {
		return errors.New("config: BOOKROOM_S3_BUCKET is required when BOOKROOM_STORAGE_BACKEND=s3")
	}
	if c.S3AccessKey == "" {
		return errors.New("config: BOOKROOM_S3_ACCESS_KEY is required when BOOKROOM_STORAGE_BACKEND=s3")
	}
	if c.S3SecretKey == "" {
		return errors.New("config: BOOKROOM_S3_SECRET_KEY is required when BOOKROOM_STORAGE_BACKEND=s3")
	}
	return nil
}

func (c *Config) normalizeCORSOrigins() error {
	out := c.CORSOrigins[:0]
	for _, raw := range c.CORSOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			continue
		}
		if origin != "*" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
				return fmt.Errorf("config: BOOKROOM_CORS_ORIGINS entry %q must be \"*\", an http(s) origin, or tauri://localhost / capacitor://localhost", raw)
			}
			scheme := strings.ToLower(u.Scheme)
			host := u.Host
			switch scheme {
			case "http", "https":
			case "tauri", "capacitor":
				if !strings.EqualFold(host, "localhost") {
					return fmt.Errorf("config: BOOKROOM_CORS_ORIGINS entry %q must be \"*\", an http(s) origin, or tauri://localhost / capacitor://localhost", raw)
				}
				host = "localhost"
			default:
				return fmt.Errorf("config: BOOKROOM_CORS_ORIGINS entry %q must be \"*\", an http(s) origin, or tauri://localhost / capacitor://localhost", raw)
			}
			origin = scheme + "://" + host
		}
		out = append(out, origin)
	}
	c.CORSOrigins = out
	return nil
}

func (c *Config) normalizeTrustedProxies() error {
	if len(c.TrustedProxies) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.TrustedProxies))
	for _, raw := range c.TrustedProxies {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				return fmt.Errorf("config: BOOKROOM_TRUSTED_PROXIES invalid CIDR %q: %w", raw, err)
			}
			out = append(out, p.String())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return fmt.Errorf("config: BOOKROOM_TRUSTED_PROXIES invalid IP %q: %w", raw, err)
		}
		out = append(out, addr.Unmap().String())
	}
	c.TrustedProxies = out
	return nil
}

// DBPath is the SQLite database file.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "bookroom.db") }

const minSecretLen = 32

func loadOrCreateSecret(path string) (string, error) {
	for attempt := 0; attempt < 4; attempt++ {
		if secret, err := readSecretFile(path); err == nil && len(secret) >= minSecretLen {
			return secret, nil
		} else if err == nil {
			// Empty/short/truncated file (< minSecretLen bytes): crashed first boot or lost create race (B2-22, S3-09).
			// Remove and regenerate instead of persisting a low-entropy secret or crash-looping.
			if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return "", rmErr
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		secret := hex.EncodeToString(buf)
		tmp, err := os.CreateTemp(filepath.Dir(path), ".bookroom-secret-*")
		if err != nil {
			return "", fmt.Errorf("config: create temp %s: %w", path, err)
		}
		tmpPath := tmp.Name()
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("config: chmod %s: %w", tmpPath, err)
		}
		if _, err := tmp.WriteString(secret + "\n"); err != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("config: write %s: %w", path, err)
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("config: sync %s: %w", path, err)
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("config: close %s: %w", path, err)
		}
		// Atomic link avoids exposing an empty pre-write file to concurrent readers.
		err = os.Link(tmpPath, path)
		_ = os.Remove(tmpPath)
		if errors.Is(err, os.ErrExist) {
			continue // lost the race; read the winner's completed secret
		}
		if err == nil {
			return secret, nil
		}
		// Fallback to O_EXCL on filesystems without hardlink support.
		f, oerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(oerr, os.ErrExist) {
			continue
		}
		if oerr != nil {
			return "", fmt.Errorf("config: write %s: %w", path, oerr)
		}
		if _, werr := f.WriteString(secret + "\n"); werr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return "", fmt.Errorf("config: write %s: %w", path, werr)
		}
		if serr := f.Sync(); serr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return "", fmt.Errorf("config: write %s: %w", path, serr)
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(path)
			return "", fmt.Errorf("config: write %s: %w", path, cerr)
		}
		return secret, nil
	}
	return "", fmt.Errorf("config: secret file %s kept changing during first boot", path)
}

// readSecretFile refuses symlinks and non-regular files and repairs over-broad permissions, so a
// planted link cannot redirect the JWT/storage secret to an attacker-chosen file (F-52).
func readSecretFile(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("config: secret file %s is a symlink; refusing to follow it", path)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("config: secret file %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			return "", fmt.Errorf("config: tighten permissions on %s: %w", path, err)
		}
	}
	f, err := openSecretReadOnly(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fst.Mode().IsRegular() {
		return "", fmt.Errorf("config: secret file %s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}
