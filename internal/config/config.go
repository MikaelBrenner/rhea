package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Duration wraps time.Duration for human-readable TOML decoding (e.g. "60s", "5m").
type Duration struct {
	time.Duration
}

// UnmarshalText parses a Go duration string and rejects negative values.
func (d *Duration) UnmarshalText(text []byte) error {
	raw := strings.TrimSpace(string(text))
	if raw == "" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if parsed < 0 {
		return fmt.Errorf("duration %q must not be negative", raw)
	}
	d.Duration = parsed
	return nil
}

// MarshalText formats the duration as a Go duration string.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(d.String()), nil
}

// ByteSize wraps int64 for human-readable byte sizes (e.g. "512MB", "10MiB", "64KB").
type ByteSize int64

// UnmarshalText parses a human-readable byte size string.
func (b *ByteSize) UnmarshalText(text []byte) error {
	raw := strings.TrimSpace(string(text))
	if raw == "" {
		*b = 0
		return nil
	}
	upper := strings.ToUpper(raw)

	type unit struct {
		suffix string
		mult   int64
	}
	// Longer suffixes must come before shorter ones (e.g. "MIB" before "MB" before "B").
	units := []unit{
		{"TIB", 1 << 40},
		{"GIB", 1 << 30},
		{"MIB", 1 << 20},
		{"KIB", 1 << 10},
		{"TB", 1_000_000_000_000},
		{"GB", 1_000_000_000},
		{"MB", 1_000_000},
		{"KB", 1_000},
		{"B", 1},
	}

	mult := int64(1)
	numPart := upper
	for _, u := range units {
		if strings.HasSuffix(upper, u.suffix) {
			mult = u.mult
			numPart = strings.TrimSpace(strings.TrimSuffix(upper, u.suffix))
			break
		}
	}

	val, err := strconv.ParseInt(numPart, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid byte size %q: %w", raw, err)
	}
	if val < 0 {
		return fmt.Errorf("byte size %q must not be negative", raw)
	}
	if val > 0 && mult > 1 && val > (1<<63-1)/mult {
		return fmt.Errorf("byte size %q overflows int64", raw)
	}
	*b = ByteSize(val * mult)
	return nil
}

// MarshalText formats the byte size as an integer byte count string.
func (b ByteSize) MarshalText() ([]byte, error) {
	return []byte(strconv.FormatInt(int64(b), 10)), nil
}

// Config is the root configuration loaded from rhea.toml.
type Config struct {
	Server    ServerConfig     `toml:"server"`
	Admin     AdminConfig      `toml:"admin"`
	Cache     CacheConfig      `toml:"cache"`
	Logging   LoggingConfig    `toml:"logging"`
	Reload    ReloadConfig     `toml:"reload"`
	Upstreams []UpstreamConfig `toml:"upstreams"`
}

// ServerConfig configures the public proxy HTTP/HTTPS listener.
type ServerConfig struct {
	Listen            string    `toml:"listen"`
	ShutdownTimeout   Duration  `toml:"shutdown_timeout"`
	ReadHeaderTimeout Duration  `toml:"read_header_timeout"`
	IdleTimeout       Duration  `toml:"idle_timeout"`
	UpstreamTimeout   Duration  `toml:"upstream_timeout"`
	TLS               TLSConfig `toml:"tls"`
}

// TLSConfig configures optional HTTPS via static certs or Let's Encrypt ACME.
type TLSConfig struct {
	Enabled        bool     `toml:"enabled"`
	CertFile       string   `toml:"cert_file"`
	KeyFile        string   `toml:"key_file"`
	ACMEDomains    []string `toml:"acme_domains"`
	ACMEEmail      string   `toml:"acme_email"`
	ACMECacheDir   string   `toml:"acme_cache_dir"`
	ACMEHTTPListen string   `toml:"acme_http_listen"`
}

// IsACME reports whether TLS is configured to use automatic Let's Encrypt certificates.
func (t TLSConfig) IsACME() bool {
	return t.Enabled && len(t.ACMEDomains) > 0
}

// IsStatic reports whether TLS is configured with static certificate/key files.
func (t TLSConfig) IsStatic() bool {
	return t.Enabled && t.CertFile != "" && t.KeyFile != ""
}

// AdminConfig configures the internal admin HTTP API.
type AdminConfig struct {
	Enabled     *bool  `toml:"enabled"`
	Listen      string `toml:"listen"`
	BearerToken string `toml:"bearer_token"`
}

// IsEnabled reports whether the admin API server should run.
func (a AdminConfig) IsEnabled() bool {
	if a.Enabled != nil {
		return *a.Enabled
	}
	return strings.TrimSpace(a.Listen) != ""
}

// CacheConfig configures global cache memory limits and sharding.
type CacheConfig struct {
	MaxMemory    ByteSize `toml:"max_memory"`
	MaxBodySize  ByteSize `toml:"max_body_size"`
	Shards       int      `toml:"shards"`
	ReapInterval Duration `toml:"reap_interval"`
}

// LoggingConfig configures structured logging.
type LoggingConfig struct {
	Level  string `toml:"level"`
	Format string `toml:"format"`
}

// ReloadConfig configures automatic file-watch config reloading.
type ReloadConfig struct {
	WatchFile bool `toml:"watch_file"`
}

// UpstreamConfig defines a single backend service and its opt-in cached routes.
type UpstreamConfig struct {
	Name            string        `toml:"name"`
	Target          string        `toml:"target"`
	Host            string        `toml:"host"`
	PathPrefix      string        `toml:"path_prefix"`
	StripPrefix     bool          `toml:"strip_prefix"`
	PreserveHost    bool          `toml:"preserve_host"`
	MaxIdleConns    int           `toml:"max_idle_conns"`
	IdleConnTimeout Duration      `toml:"idle_conn_timeout"`
	Routes          []RouteConfig `toml:"routes"`

	// TargetURL is populated during validation.
	TargetURL *url.URL `toml:"-"`
}

// RouteConfig defines an opt-in cached route under an upstream.
type RouteConfig struct {
	Path                       string   `toml:"path"`
	TTL                        Duration `toml:"ttl"`
	StaleTTL                   Duration `toml:"stale_ttl"`
	MaxEntries                 int      `toml:"max_entries"`
	Exclude                    []string `toml:"exclude"`
	IgnoreQueryParams          []string `toml:"ignore_query_params"`
	VaryHeaders                []string `toml:"vary_headers"`
	IgnoreUpstreamCacheControl bool     `toml:"ignore_upstream_cache_control"`
	AllowWithAuth              bool     `toml:"allow_with_auth"`
	AllowWithCookies           bool     `toml:"allow_with_cookies"`
	CacheableStatuses          []int    `toml:"cacheable_statuses"`
	CacheHeaders               *bool    `toml:"cache_headers"`

	// Computed fields populated during validation.
	ID          string `toml:"-"`
	Fingerprint string `toml:"-"`
}

// EmitCacheHeaders reports whether X-Cache and Age headers should be emitted.
func (r RouteConfig) EmitCacheHeaders() bool {
	if r.CacheHeaders == nil {
		return true
	}
	return *r.CacheHeaders
}

// IsCacheableStatus reports whether the HTTP response status code is eligible for caching.
func (r RouteConfig) IsCacheableStatus(code int) bool {
	if len(r.CacheableStatuses) == 0 {
		return code >= 200 && code < 300 && code != http.StatusPartialContent
	}
	for _, allowed := range r.CacheableStatuses {
		if allowed == code {
			return true
		}
	}
	return false
}

// Load reads, parses, applies defaults, and validates a rhea.toml configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // configuration file path is explicitly provided by the operator
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(data)
}

// Parse parses TOML bytes, applies defaults and env overrides, and validates the config.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("parse TOML config: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("unknown configuration key(s): %s", strings.Join(keys, ", "))
	}

	cfg.applyDefaults()
	cfg.applyEnvOverrides()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.Server.Listen) == "" {
		if c.Server.TLS.Enabled {
			c.Server.Listen = ":443"
		} else {
			c.Server.Listen = ":8080"
		}
	}
	if c.Server.ShutdownTimeout.Duration == 0 {
		c.Server.ShutdownTimeout = Duration{15 * time.Second}
	}
	if c.Server.ReadHeaderTimeout.Duration == 0 {
		c.Server.ReadHeaderTimeout = Duration{10 * time.Second}
	}
	if c.Server.IdleTimeout.Duration == 0 {
		c.Server.IdleTimeout = Duration{120 * time.Second}
	}
	if c.Server.UpstreamTimeout.Duration == 0 {
		c.Server.UpstreamTimeout = Duration{30 * time.Second}
	}

	if c.Server.TLS.Enabled && len(c.Server.TLS.ACMEDomains) > 0 {
		if strings.TrimSpace(c.Server.TLS.ACMECacheDir) == "" {
			c.Server.TLS.ACMECacheDir = "./certs"
		}
	}

	if c.Admin.Enabled == nil && strings.TrimSpace(c.Admin.Listen) == "" {
		c.Admin.Listen = "127.0.0.1:9091"
	}

	if c.Cache.MaxMemory == 0 {
		c.Cache.MaxMemory = ByteSize(256 * 1024 * 1024) // 256 MiB
	}
	if c.Cache.MaxBodySize == 0 {
		c.Cache.MaxBodySize = ByteSize(10 * 1024 * 1024) // 10 MiB
	}
	if c.Cache.Shards == 0 {
		c.Cache.Shards = 64
	}
	if c.Cache.ReapInterval.Duration == 0 {
		c.Cache.ReapInterval = Duration{30 * time.Second}
	}

	if strings.TrimSpace(c.Logging.Level) == "" {
		c.Logging.Level = "info"
	}
	if strings.TrimSpace(c.Logging.Format) == "" {
		c.Logging.Format = "text"
	}

	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		if strings.TrimSpace(u.PathPrefix) == "" {
			u.PathPrefix = "/"
		}
		if u.MaxIdleConns == 0 {
			u.MaxIdleConns = 100
		}
		if u.IdleConnTimeout.Duration == 0 {
			u.IdleConnTimeout = Duration{90 * time.Second}
		}
		for j := range u.Routes {
			r := &u.Routes[j]
			if r.MaxEntries == 0 {
				r.MaxEntries = 1000
			}
			// Canonicalize vary headers once at load time for fast lookups.
			for k := range r.VaryHeaders {
				r.VaryHeaders[k] = http.CanonicalHeaderKey(strings.TrimSpace(r.VaryHeaders[k]))
			}
		}
	}
}

func (c *Config) applyEnvOverrides() {
	if token := os.Getenv("RHEA_ADMIN_TOKEN"); token != "" {
		c.Admin.BearerToken = token
	}
}

// Validate checks all configuration constraints and computes derived route metadata.
func (c *Config) Validate() error {
	var errs []error

	if err := validateTLS(c.Server.TLS); err != nil {
		errs = append(errs, err)
	}

	if c.Admin.IsEnabled() && strings.TrimSpace(c.Admin.Listen) == "" {
		errs = append(errs, errors.New("admin.listen must be set when admin is enabled"))
	}

	if c.Cache.MaxMemory <= 0 {
		errs = append(errs, errors.New("cache.max_memory must be positive"))
	}
	if c.Cache.MaxBodySize <= 0 {
		errs = append(errs, errors.New("cache.max_body_size must be positive"))
	}
	if c.Cache.MaxBodySize > c.Cache.MaxMemory {
		errs = append(errs, fmt.Errorf("cache.max_body_size (%d) must not exceed cache.max_memory (%d)", c.Cache.MaxBodySize, c.Cache.MaxMemory))
	}
	if c.Cache.Shards <= 0 || (c.Cache.Shards&(c.Cache.Shards-1)) != 0 {
		errs = append(errs, fmt.Errorf("cache.shards (%d) must be a positive power of two", c.Cache.Shards))
	}

	switch strings.ToLower(c.Logging.Level) {
	case "debug", "info", "warn", "error":
		c.Logging.Level = strings.ToLower(c.Logging.Level)
	default:
		errs = append(errs, fmt.Errorf("logging.level %q must be one of debug, info, warn, error", c.Logging.Level))
	}

	switch strings.ToLower(c.Logging.Format) {
	case "text", "json":
		c.Logging.Format = strings.ToLower(c.Logging.Format)
	default:
		errs = append(errs, fmt.Errorf("logging.format %q must be one of text, json", c.Logging.Format))
	}

	if len(c.Upstreams) == 0 {
		errs = append(errs, errors.New("at least one [[upstreams]] entry is required"))
	}

	seenUpstreams := make(map[string]struct{}, len(c.Upstreams))
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		u.Name = strings.TrimSpace(u.Name)
		if u.Name == "" {
			errs = append(errs, fmt.Errorf("upstreams[%d].name is required", i))
			continue
		}
		if _, dup := seenUpstreams[u.Name]; dup {
			errs = append(errs, fmt.Errorf("duplicate upstream name %q", u.Name))
		}
		seenUpstreams[u.Name] = struct{}{}

		parsedURL, err := url.Parse(strings.TrimSpace(u.Target))
		if err != nil || parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			errs = append(errs, fmt.Errorf("upstream %q: target %q must be a valid http or https URL", u.Name, u.Target))
		} else {
			u.TargetURL = parsedURL
		}

		if !strings.HasPrefix(u.PathPrefix, "/") {
			errs = append(errs, fmt.Errorf("upstream %q: path_prefix %q must start with '/'", u.Name, u.PathPrefix))
		}
		u.Host = strings.ToLower(strings.TrimSpace(u.Host))

		seenRoutes := make(map[string]struct{}, len(u.Routes))
		for j := range u.Routes {
			r := &u.Routes[j]
			r.Path = strings.TrimSpace(r.Path)
			if r.Path == "" || !strings.HasPrefix(r.Path, "/") {
				errs = append(errs, fmt.Errorf("upstream %q route[%d]: path %q must start with '/'", u.Name, j, r.Path))
				continue
			}
			if _, dup := seenRoutes[r.Path]; dup {
				errs = append(errs, fmt.Errorf("upstream %q: duplicate route path %q", u.Name, r.Path))
			}
			seenRoutes[r.Path] = struct{}{}

			if r.TTL.Duration <= 0 {
				errs = append(errs, fmt.Errorf("upstream %q route %q: ttl must be greater than 0", u.Name, r.Path))
			}
			if r.StaleTTL.Duration < 0 {
				errs = append(errs, fmt.Errorf("upstream %q route %q: stale_ttl must not be negative", u.Name, r.Path))
			}
			if r.MaxEntries < 0 {
				errs = append(errs, fmt.Errorf("upstream %q route %q: max_entries must not be negative", u.Name, r.Path))
			}
			for _, ex := range r.Exclude {
				if !strings.HasPrefix(strings.TrimSpace(ex), "/") {
					errs = append(errs, fmt.Errorf("upstream %q route %q: exclude pattern %q must start with '/'", u.Name, r.Path, ex))
				}
			}
			for _, status := range r.CacheableStatuses {
				if status < 100 || status > 599 {
					errs = append(errs, fmt.Errorf("upstream %q route %q: invalid HTTP status %d in cacheable_statuses", u.Name, r.Path, status))
				}
			}

			r.ID = u.Name + ":" + r.Path
			r.Fingerprint = computeRouteFingerprint(u, r)
		}
	}

	return errors.Join(errs...)
}

func validateTLS(tlsCfg TLSConfig) error {
	if !tlsCfg.Enabled {
		return nil
	}
	hasCert := strings.TrimSpace(tlsCfg.CertFile) != ""
	hasKey := strings.TrimSpace(tlsCfg.KeyFile) != ""
	hasStatic := hasCert || hasKey
	hasACME := len(tlsCfg.ACMEDomains) > 0

	if hasCert != hasKey {
		return errors.New("server.tls: both cert_file and key_file must be provided together")
	}
	if !hasStatic && !hasACME {
		return errors.New("server.tls: enabled=true requires either cert_file/key_file or acme_domains")
	}
	if hasStatic && hasACME {
		return errors.New("server.tls: configure either static cert_file/key_file or acme_domains, not both")
	}
	for _, d := range tlsCfg.ACMEDomains {
		if strings.TrimSpace(d) == "" {
			return errors.New("server.tls: acme_domains must not contain empty entries")
		}
	}
	return nil
}

// computeRouteFingerprint hashes every setting that affects cached responses for a route
// so hot-reload can flush only changed routes while preserving warm cache entries for unchanged ones.
func computeRouteFingerprint(u *UpstreamConfig, r *RouteConfig) string {
	type fingerprintInput struct {
		Target                     string   `json:"target"`
		Host                       string   `json:"host"`
		PathPrefix                 string   `json:"path_prefix"`
		StripPrefix                bool     `json:"strip_prefix"`
		PreserveHost               bool     `json:"preserve_host"`
		Path                       string   `json:"path"`
		TTL                        int64    `json:"ttl"`
		StaleTTL                   int64    `json:"stale_ttl"`
		Exclude                    []string `json:"exclude"`
		IgnoreQueryParams          []string `json:"ignore_query_params"`
		VaryHeaders                []string `json:"vary_headers"`
		IgnoreUpstreamCacheControl bool     `json:"ignore_upstream_cache_control"`
		AllowWithAuth              bool     `json:"allow_with_auth"`
		AllowWithCookies           bool     `json:"allow_with_cookies"`
		CacheableStatuses          []int    `json:"cacheable_statuses"`
		EmitCacheHeaders           bool     `json:"emit_cache_headers"`
	}

	ex := append([]string(nil), r.Exclude...)
	sort.Strings(ex)
	iqp := append([]string(nil), r.IgnoreQueryParams...)
	sort.Strings(iqp)
	vh := append([]string(nil), r.VaryHeaders...)
	sort.Strings(vh)
	cs := append([]int(nil), r.CacheableStatuses...)
	sort.Ints(cs)

	raw, _ := json.Marshal(fingerprintInput{
		Target:                     u.Target,
		Host:                       u.Host,
		PathPrefix:                 u.PathPrefix,
		StripPrefix:                u.StripPrefix,
		PreserveHost:               u.PreserveHost,
		Path:                       r.Path,
		TTL:                        int64(r.TTL.Duration),
		StaleTTL:                   int64(r.StaleTTL.Duration),
		Exclude:                    ex,
		IgnoreQueryParams:          iqp,
		VaryHeaders:                vh,
		IgnoreUpstreamCacheControl: r.IgnoreUpstreamCacheControl,
		AllowWithAuth:              r.AllowWithAuth,
		AllowWithCookies:           r.AllowWithCookies,
		CacheableStatuses:          cs,
		EmitCacheHeaders:           r.EmitCacheHeaders(),
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// DiffRoutes compares oldCfg and newCfg and returns the route IDs that must be
// flushed (removed or modified) and the route IDs whose cached entries can stay warm.
func DiffRoutes(oldCfg, newCfg *Config) (flushed []string, kept []string) {
	oldMap := make(map[string]string)
	if oldCfg != nil {
		for _, u := range oldCfg.Upstreams {
			for _, r := range u.Routes {
				oldMap[r.ID] = r.Fingerprint
			}
		}
	}

	newMap := make(map[string]string)
	if newCfg != nil {
		for _, u := range newCfg.Upstreams {
			for _, r := range u.Routes {
				newMap[r.ID] = r.Fingerprint
			}
		}
	}

	for id, oldFP := range oldMap {
		newFP, exists := newMap[id]
		if !exists || newFP != oldFP {
			flushed = append(flushed, id)
		} else {
			kept = append(kept, id)
		}
	}

	sort.Strings(flushed)
	sort.Strings(kept)
	return flushed, kept
}
