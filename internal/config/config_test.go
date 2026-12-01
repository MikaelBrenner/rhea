package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestByteSizeUnmarshal(t *testing.T) {
	tests := []struct {
		in      string
		want    ByteSize
		wantErr bool
	}{
		{"0", 0, false},
		{"512", 512, false},
		{"512B", 512, false},
		{"64KB", 64_000, false},
		{"64KiB", 64 * 1024, false},
		{"10MB", 10_000_000, false},
		{"10MiB", 10 * 1024 * 1024, false},
		{"1GB", 1_000_000_000, false},
		{"2GiB", 2 * 1024 * 1024 * 1024, false},
		{"1tb", 1_000_000_000_000, false},
		{"1TiB", 1 << 40, false},
		{"-10MB", 0, true},
		{"abc", 0, true},
	}

	for _, tc := range tests {
		var b ByteSize
		err := b.UnmarshalText([]byte(tc.in))
		if (err != nil) != tc.wantErr {
			t.Errorf("ByteSize(%q): err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && b != tc.want {
			t.Errorf("ByteSize(%q): got %d, want %d", tc.in, b, tc.want)
		}
	}
}

func TestDurationUnmarshal(t *testing.T) {
	var d Duration
	if err := d.UnmarshalText([]byte("1m30s")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Duration != 90*time.Second {
		t.Fatalf("got %v, want 90s", d.Duration)
	}

	if err := d.UnmarshalText([]byte("-5s")); err == nil {
		t.Fatal("expected error for negative duration")
	}
	if err := d.UnmarshalText([]byte("notaduration")); err == nil {
		t.Fatal("expected error for invalid duration")
	}
}

func TestParseValidMinimalConfigAndDefaults(t *testing.T) {
	raw := `
[[upstreams]]
name = "api"
target = "http://localhost:10200"

  [[upstreams.routes]]
  path = "/api/catalog/*"
  ttl = "60s"
  stale_ttl = "5m"
  exclude = ["/api/catalog/live/*"]
  vary_headers = ["accept-language"]
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if cfg.Server.Listen != ":8080" {
		t.Errorf("Listen = %q, want :8080", cfg.Server.Listen)
	}
	if cfg.Admin.Listen != "127.0.0.1:9091" || !cfg.Admin.IsEnabled() {
		t.Errorf("unexpected Admin defaults: %+v", cfg.Admin)
	}
	if cfg.Cache.Shards != 64 {
		t.Errorf("Shards = %d, want 64", cfg.Cache.Shards)
	}
	if cfg.Cache.MaxMemory != ByteSize(256*1024*1024) {
		t.Errorf("MaxMemory = %d", cfg.Cache.MaxMemory)
	}
	if cfg.Logging.Level != "info" || cfg.Logging.Format != "text" {
		t.Errorf("Logging defaults = %+v", cfg.Logging)
	}

	u := cfg.Upstreams[0]
	if u.PathPrefix != "/" {
		t.Errorf("PathPrefix = %q, want /", u.PathPrefix)
	}
	if u.TargetURL == nil || u.TargetURL.Host != "localhost:10200" {
		t.Errorf("TargetURL = %v", u.TargetURL)
	}
	r := u.Routes[0]
	if r.ID != "api:/api/catalog/*" {
		t.Errorf("Route ID = %q", r.ID)
	}
	if r.MaxEntries != 1000 {
		t.Errorf("MaxEntries = %d, want 1000", r.MaxEntries)
	}
	if r.VaryHeaders[0] != "Accept-Language" {
		t.Errorf("VaryHeaders not canonicalized: %v", r.VaryHeaders)
	}
	if !r.EmitCacheHeaders() {
		t.Error("EmitCacheHeaders should default to true")
	}
	if !r.IsCacheableStatus(200) || r.IsCacheableStatus(206) || r.IsCacheableStatus(404) || r.IsCacheableStatus(500) {
		t.Error("default IsCacheableStatus mismatch")
	}
}

func TestParseRejectsUnknownKeys(t *testing.T) {
	raw := `
[cache]
max_entry = 100

[[upstreams]]
name = "api"
target = "http://localhost:10200"
`
	_, err := Parse([]byte(raw))
	if err == nil || !strings.Contains(err.Error(), "cache.max_entry") {
		t.Fatalf("expected unknown key error mentioning cache.max_entry, got: %v", err)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name:    "no upstreams",
			toml:    `[server]` + "\n" + `listen = ":8080"`,
			wantSub: "at least one [[upstreams]]",
		},
		{
			name: "duplicate upstream names",
			toml: `
[[upstreams]]
name = "api"
target = "http://localhost:1"
[[upstreams]]
name = "api"
target = "http://localhost:2"
`,
			wantSub: "duplicate upstream name",
		},
		{
			name: "invalid target URL",
			toml: `
[[upstreams]]
name = "api"
target = "ftp://localhost:21"
`,
			wantSub: "valid http or https URL",
		},
		{
			name: "missing route ttl",
			toml: `
[[upstreams]]
name = "api"
target = "http://localhost:8000"
  [[upstreams.routes]]
  path = "/items/*"
`,
			wantSub: "ttl must be greater than 0",
		},
		{
			name: "non-power-of-two shards",
			toml: `
[cache]
shards = 12
[[upstreams]]
name = "api"
target = "http://localhost:8000"
`,
			wantSub: "power of two",
		},
		{
			name: "max_body_size exceeds max_memory",
			toml: `
[cache]
max_memory = "1MB"
max_body_size = "2MB"
[[upstreams]]
name = "api"
target = "http://localhost:8000"
`,
			wantSub: "must not exceed cache.max_memory",
		},
		{
			name: "tls enabled without cert or acme",
			toml: `
[server.tls]
enabled = true
[[upstreams]]
name = "api"
target = "http://localhost:8000"
`,
			wantSub: "requires either cert_file/key_file or acme_domains",
		},
		{
			name: "tls both static and acme",
			toml: `
[server.tls]
enabled = true
cert_file = "cert.pem"
key_file = "key.pem"
acme_domains = ["example.com"]
[[upstreams]]
name = "api"
target = "http://localhost:8000"
`,
			wantSub: "not both",
		},
		{
			name: "tls half static pair",
			toml: `
[server.tls]
enabled = true
cert_file = "cert.pem"
[[upstreams]]
name = "api"
target = "http://localhost:8000"
`,
			wantSub: "both cert_file and key_file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestEnvAdminTokenOverride(t *testing.T) {
	t.Setenv("RHEA_ADMIN_TOKEN", "super-secret")
	raw := `
[[upstreams]]
name = "api"
target = "http://localhost:10200"
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Admin.BearerToken != "super-secret" {
		t.Errorf("BearerToken = %q, want super-secret", cfg.Admin.BearerToken)
	}
}

func TestDiffRoutes(t *testing.T) {
	oldTOML := `
[[upstreams]]
name = "api"
target = "http://localhost:10200"
  [[upstreams.routes]]
  path = "/a/*"
  ttl = "60s"
  [[upstreams.routes]]
  path = "/b/*"
  ttl = "60s"
  [[upstreams.routes]]
  path = "/c/*"
  ttl = "60s"
`
	newTOML := `
[[upstreams]]
name = "api"
target = "http://localhost:10200"
  [[upstreams.routes]]
  path = "/a/*"
  ttl = "60s"
  [[upstreams.routes]]
  path = "/b/*"
  ttl = "120s"
  [[upstreams.routes]]
  path = "/d/*"
  ttl = "30s"
`
	oldCfg, err := Parse([]byte(oldTOML))
	if err != nil {
		t.Fatal(err)
	}
	newCfg, err := Parse([]byte(newTOML))
	if err != nil {
		t.Fatal(err)
	}

	flushed, kept := DiffRoutes(oldCfg, newCfg)
	if len(kept) != 1 || kept[0] != "api:/a/*" {
		t.Errorf("kept = %v, want [api:/a/*]", kept)
	}
	if len(flushed) != 2 || flushed[0] != "api:/b/*" || flushed[1] != "api:/c/*" {
		t.Errorf("flushed = %v, want [api:/b/* api:/c/*]", flushed)
	}
}

func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rhea.toml")
	content := `
[server.tls]
enabled = true
cert_file = "server.crt"
key_file = "server.key"

[[upstreams]]
name = "api"
target = "http://localhost:10200"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !cfg.Server.TLS.IsStatic() || cfg.Server.TLS.IsACME() {
		t.Errorf("expected static TLS mode")
	}
	if cfg.Server.Listen != ":443" {
		t.Errorf("default TLS listen = %q, want :443", cfg.Server.Listen)
	}
}
