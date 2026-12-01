package router

import (
	"testing"

	"github.com/MikaelBrenner/rhea/internal/config"
)

func TestRouterMultiUpstreamAndSubrouteRules(t *testing.T) {
	raw := `
[[upstreams]]
name = "web"
target = "http://localhost:3000"
path_prefix = "/"

[[upstreams]]
name = "api"
target = "http://localhost:10200"
path_prefix = "/api"
strip_prefix = true

  [[upstreams.routes]]
  path = "/api/catalog/*"
  ttl = "60s"
  exclude = [
    "/api/catalog/live/*",
    "/api/catalog/*/inventory",
  ]
  ignore_query_params = ["utm_*", "fbclid"]

  [[upstreams.routes]]
  path = "/api/catalog/live/featured"
  ttl = "10s"

  [[upstreams.routes]]
  path = "/api/users/:id/profile"
  ttl = "30s"

[[upstreams]]
name = "tenant"
target = "http://localhost:10300"
host = "*.tenant.example.com"
path_prefix = "/"

  [[upstreams.routes]]
  path = "/config"
  ttl = "5m"

[[upstreams]]
name = "admin-host"
target = "http://localhost:10400"
host = "special.tenant.example.com"
path_prefix = "/"
`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	rt := New(cfg)
	defer rt.CloseIdleConnections()

	tests := []struct {
		name         string
		host         string
		path         string
		wantUpstream string
		wantRouteID  string
		wantExcluded bool
	}{
		{
			name:         "cached prefix wildcard match",
			host:         "example.com:8080",
			path:         "/api/catalog/shoes/42",
			wantUpstream: "api",
			wantRouteID:  "api:/api/catalog/*",
		},
		{
			name:         "subroute prefix exclusion",
			host:         "example.com",
			path:         "/api/catalog/live/ticker",
			wantUpstream: "api",
			wantRouteID:  "",
			wantExcluded: true,
		},
		{
			name:         "subroute inline wildcard exclusion",
			host:         "example.com",
			path:         "/api/catalog/sku-99/inventory",
			wantUpstream: "api",
			wantRouteID:  "",
			wantExcluded: true,
		},
		{
			name:         "more-specific exact route overrides broader exclude",
			host:         "example.com",
			path:         "/api/catalog/live/featured",
			wantUpstream: "api",
			wantRouteID:  "api:/api/catalog/live/featured",
		},
		{
			name:         "param segment route match",
			host:         "example.com",
			path:         "/api/users/42/profile",
			wantUpstream: "api",
			wantRouteID:  "api:/api/users/:id/profile",
		},
		{
			name:         "param segment route does not match extra depth",
			host:         "example.com",
			path:         "/api/users/42/profile/extra",
			wantUpstream: "api",
			wantRouteID:  "",
		},
		{
			name:         "strictly opt-in unconfigured api path bypasses",
			host:         "example.com",
			path:         "/api/orders",
			wantUpstream: "api",
			wantRouteID:  "",
		},
		{
			name:         "segment boundary protects /apiv2 from matching /api",
			host:         "example.com",
			path:         "/apiv2/catalog/1",
			wantUpstream: "web",
			wantRouteID:  "",
		},
		{
			name:         "wildcard host upstream match",
			host:         "acme.tenant.example.com:443",
			path:         "/config",
			wantUpstream: "tenant",
			wantRouteID:  "tenant:/config",
		},
		{
			name:         "exact host beats wildcard host",
			host:         "SPECIAL.TENANT.EXAMPLE.COM",
			path:         "/config",
			wantUpstream: "admin-host",
			wantRouteID:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, ok := rt.Match(tc.host, tc.path)
			if !ok {
				t.Fatalf("expected match for %s%s", tc.host, tc.path)
			}
			if res.Upstream.Config.Name != tc.wantUpstream {
				t.Errorf("upstream = %q, want %q", res.Upstream.Config.Name, tc.wantUpstream)
			}
			gotRoute := ""
			if res.Route != nil {
				gotRoute = res.Route.Config.ID
			}
			if gotRoute != tc.wantRouteID {
				t.Errorf("route = %q, want %q", gotRoute, tc.wantRouteID)
			}
			if res.Excluded != tc.wantExcluded {
				t.Errorf("excluded = %v, want %v", res.Excluded, tc.wantExcluded)
			}
		})
	}

	// Verify strip_prefix rewrite and query param ignore matcher.
	res, _ := rt.Match("example.com", "/api/catalog/shoes")
	if got := res.Upstream.RewritePath("/api/catalog/shoes"); got != "/catalog/shoes" {
		t.Errorf("RewritePath = %q, want /catalog/shoes", got)
	}
	if got := res.Upstream.RewritePath("/api"); got != "/" {
		t.Errorf("RewritePath(/api) = %q, want /", got)
	}
	if !res.Route.ShouldIgnoreQueryParam("utm_source") || !res.Route.ShouldIgnoreQueryParam("fbclid") || res.Route.ShouldIgnoreQueryParam("page") {
		t.Error("ShouldIgnoreQueryParam mismatch")
	}
}

func TestRouterMatchZeroAllocs(t *testing.T) {
	raw := `
[[upstreams]]
name = "api"
target = "http://localhost:10200"
path_prefix = "/api"
  [[upstreams.routes]]
  path = "/api/catalog/*"
  ttl = "60s"
  exclude = ["/api/catalog/live/*", "/api/catalog/*/inventory"]
  [[upstreams.routes]]
  path = "/api/users/:id/profile"
  ttl = "30s"
`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	rt := New(cfg)
	defer rt.CloseIdleConnections()

	allocs := testing.AllocsPerRun(1000, func() {
		res, ok := rt.Match("api.example.com:8080", "/api/catalog/shoes/42")
		if !ok || res.Route == nil {
			t.Fatal("unexpected miss")
		}
	})
	if allocs != 0 {
		t.Errorf("Router.Match allocated %.2f allocs/op, want 0", allocs)
	}
}
