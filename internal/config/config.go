// Package config loads BookRoom settings from BOOKROOM_* environment variables.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"

	"bookroom/internal/proxy"
)

// Config is the complete runtime configuration. Every field maps to one environment variable; see
// docs/operations.md for the table.
type Config struct {
	Addr           string   `env:"ADDR" envDefault:":8080"`
	DataDir        string   `env:"DATA_DIR" envDefault:"./data"`
	PublicURL      string   `env:"PUBLIC_URL"`                       // external base URL for signed links; derived from the request when empty
	TrustedProxies []string `env:"TRUSTED_PROXIES" envSeparator:","` // proxy IPs/CIDRs whose X-Forwarded-Proto/Host headers are trusted
	WebDir         string   `env:"WEB_DIR"`                          // optional static Readest web build served at /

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

	ProxyAllowPrivate       bool          `env:"PROXY_ALLOW_PRIVATE"`
	ProxyAllowInternalNames bool          `env:"PROXY_ALLOW_INTERNAL_NAMES"`
	ProxyTrustedHosts       []string      `env:"PROXY_TRUSTED_HOSTS" envSeparator:","`
	TrustedSourceHosts      []string      `env:"TRUSTED_SOURCE_HOSTS" envSeparator:","`
	LegadoMemLimitMiB       int           `env:"LEGADO_MEM_LIMIT_MIB" envDefault:"384"`
	LegadoHardRSSMiB        int           `env:"LEGADO_HARD_RSS_MIB" envDefault:"512"`
	ImportHeaderTimeout     time.Duration `env:"IMPORT_HEADER_TIMEOUT" envDefault:"120s"`

	RecommendedSearchSourcesRaw string        `env:"RECOMMENDED_SEARCH_SOURCES"`
	PairSearchID                string        `env:"PAIR_SEARCH_ID" envDefault:"bookroom-search"`
	PairSearchName              string        `env:"PAIR_SEARCH_NAME" envDefault:"BookRoom Search"`
	PairSearchURL               string        `env:"PAIR_SEARCH_URL"`
	PairSearchAuthMode          string        `env:"PAIR_SEARCH_AUTH_MODE"`
	PairSearchEnabledByDefault  bool          `env:"PAIR_SEARCH_ENABLED_BY_DEFAULT" envDefault:"true"`
	DelegatedSearchSecret       string        `env:"DELEGATED_SEARCH_SECRET"`
	DelegatedSearchTTL          time.Duration `env:"DELEGATED_SEARCH_TTL" envDefault:"15m"`

	RecommendedSearchSources []RecommendedSearchSource `env:"-"`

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

// RecommendedSearchSource defines a pre-configured external search source recommended by BookRoom.
type RecommendedSearchSource struct {
	ID                      string `json:"id"`
	Name                    string `json:"name"`
	URL                     string `json:"url"`
	AuthMode                string `json:"authMode"`
	DelegatedTokenAvailable bool   `json:"delegatedTokenAvailable"`
	EnabledByDefault        *bool  `json:"enabledByDefault,omitempty"`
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
	for _, rawHost := range c.ProxyTrustedHosts {
		if strings.TrimSpace(rawHost) == "" {
			continue
		}
		if err := proxy.ValidateTrustedHost(rawHost); err != nil {
			return fmt.Errorf("config: BOOKROOM_PROXY_TRUSTED_HOSTS: %w", err)
		}
	}
	if c.DelegatedSearchSecret != "" {
		if len(c.DelegatedSearchSecret) < 16 {
			return errors.New("config: BOOKROOM_DELEGATED_SEARCH_SECRET must be at least 16 characters")
		}
		if c.DelegatedSearchSecret == c.JWTSecret {
			return errors.New("config: BOOKROOM_DELEGATED_SEARCH_SECRET must differ from BOOKROOM_JWT_SECRET")
		}
		if c.DelegatedSearchSecret == c.StorageSecret {
			return errors.New("config: BOOKROOM_DELEGATED_SEARCH_SECRET must differ from BOOKROOM_STORAGE_SECRET")
		}
	}
	if c.DelegatedSearchTTL <= 0 {
		return errors.New("config: BOOKROOM_DELEGATED_SEARCH_TTL must be positive")
	}
	if err := c.parseRecommendedSearchSources(); err != nil {
		return err
	}
	return nil
}

func (c *Config) parseRecommendedSearchSources() error {
	var list []RecommendedSearchSource
	if raw := strings.TrimSpace(c.RecommendedSearchSourcesRaw); raw != "" {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return fmt.Errorf("config: BOOKROOM_RECOMMENDED_SEARCH_SOURCES: %w", err)
		}
	}
	if pairURL := strings.TrimSpace(c.PairSearchURL); pairURL != "" {
		id := strings.TrimSpace(c.PairSearchID)
		if id == "" {
			id = "bookroom-search"
		}
		name := strings.TrimSpace(c.PairSearchName)
		if name == "" {
			name = "BookRoom Search"
		}
		mode := strings.ToLower(strings.TrimSpace(c.PairSearchAuthMode))
		if mode == "" {
			if c.DelegatedSearchSecret != "" {
				mode = "delegated"
			} else {
				mode = "public"
			}
		}
		enabled := c.PairSearchEnabledByDefault
		list = append(list, RecommendedSearchSource{
			ID:                      id,
			Name:                    name,
			URL:                     pairURL,
			AuthMode:                mode,
			DelegatedTokenAvailable: c.DelegatedSearchSecret != "" && mode == "delegated",
			EnabledByDefault:        &enabled,
		})
	}
	seen := make(map[string]bool, len(list))
	out := make([]RecommendedSearchSource, 0, len(list))
	for _, item := range list {
		item.ID = strings.TrimSpace(item.ID)
		if item.ID == "" {
			return errors.New("config: recommended search source id is required")
		}
		if seen[item.ID] {
			return fmt.Errorf("config: duplicate recommended search source id %q", item.ID)
		}
		seen[item.ID] = true
		item.Name = strings.TrimSpace(item.Name)
		if item.Name == "" {
			item.Name = item.ID
		}
		u, err := url.Parse(strings.TrimSpace(item.URL))
		if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("config: invalid recommended search source url for %q", item.ID)
		}
		item.URL = strings.TrimRight(u.String(), "/")
		item.AuthMode = strings.ToLower(strings.TrimSpace(item.AuthMode))
		if item.AuthMode == "" {
			if c.DelegatedSearchSecret != "" {
				item.AuthMode = "delegated"
			} else {
				item.AuthMode = "public"
			}
		}
		switch item.AuthMode {
		case "public", "token", "account", "delegated":
		default:
			return fmt.Errorf("config: invalid authMode %q for recommended search source %q", item.AuthMode, item.ID)
		}
		if item.AuthMode == "delegated" && c.DelegatedSearchSecret == "" {
			return fmt.Errorf("config: recommended search source %q uses authMode=delegated without BOOKROOM_DELEGATED_SEARCH_SECRET", item.ID)
		}
		if c.DelegatedSearchSecret == "" {
			item.DelegatedTokenAvailable = false
		} else if item.AuthMode == "delegated" {
			item.DelegatedTokenAvailable = true
		}
		if item.EnabledByDefault == nil {
			dflt := true
			item.EnabledByDefault = &dflt
		}
		out = append(out, item)
	}
	c.RecommendedSearchSources = out
	return nil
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
