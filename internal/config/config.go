// Package config loads BookRoom settings from BOOKROOM_* environment variables.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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

	AdminUser     string `env:"ADMIN_USER"`     // bootstrap admin created on first start when no user exists
	AdminPassword string `env:"ADMIN_PASSWORD"` // password of the bootstrap admin

	CORSOrigins []string `env:"CORS_ORIGINS" envDefault:"*" envSeparator:","`
	MaxUpload   int64    `env:"MAX_UPLOAD_BYTES" envDefault:"2147483648"`
	LogLevel    string   `env:"LOG_LEVEL" envDefault:"info"`
	LogFormat   string   `env:"LOG_FORMAT" envDefault:"text"`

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
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	if c.JWTSecret == "" {
		secret, err := loadOrCreateSecret(filepath.Join(c.DataDir, "jwt.key"))
		if err != nil {
			return err
		}
		c.JWTSecret = secret
	}
	if len(c.JWTSecret) < 32 {
		return errors.New("config: BOOKROOM_JWT_SECRET must be at least 32 characters")
	}
	if c.StorageSecret == "" {
		secret, err := loadOrCreateSecret(filepath.Join(c.DataDir, "storage.key"))
		if err != nil {
			return err
		}
		c.StorageSecret = secret
	}
	if len(c.StorageSecret) < 32 {
		return errors.New("config: BOOKROOM_STORAGE_SECRET must be at least 32 characters")
	}
	if c.StorageSecret == c.JWTSecret {
		return errors.New("config: BOOKROOM_STORAGE_SECRET must differ from BOOKROOM_JWT_SECRET")
	}
	if c.MaxUpload <= 0 {
		return errors.New("config: BOOKROOM_MAX_UPLOAD_BYTES must be positive")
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
	if c.DiscoverSearchTimeout <= 0 {
		c.DiscoverSearchTimeout = defaultDiscoverSearchTimeout
	}
	if c.DiscoverSearchPerSourceTimeout <= 0 {
		c.DiscoverSearchPerSourceTimeout = defaultDiscoverSearchPerSourceTimeout
	}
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

// DBPath is the SQLite database file.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "bookroom.db") }

func loadOrCreateSecret(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(b)), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("config: write %s: %w", path, err)
	}
	return secret, nil
}
