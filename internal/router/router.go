package router

import (
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MikaelBrenner/rhea/internal/config"
)

type patternKind uint8

const (
	patternPrefixWildcard patternKind = 1
	patternSegmented      patternKind = 2
	patternExact          patternKind = 3
)

type segment struct {
	literal  string
	wildcard bool
}

type compiledPattern struct {
	raw              string
	kind             patternKind
	prefix           string // used for patternPrefixWildcard
	segments         []segment
	trailingWildcard bool
	specificity      int
}

func compilePattern(raw string) compiledPattern {
	p := strings.TrimSpace(raw)
	if p == "" {
		p = "/"
	}

	// Fast path: exact match with no wildcards or :param segments.
	if !strings.ContainsAny(p, "*:") {
		return compiledPattern{
			raw:         p,
			kind:        patternExact,
			specificity: len(p),
		}
	}

	// Fast path: simple trailing prefix wildcard like "/api/catalog/*" or "/*" or "/api/**".
	if (strings.HasSuffix(p, "/*") || strings.HasSuffix(p, "/**")) && !hasInlineWildcard(p) {
		var prefix string
		if strings.HasSuffix(p, "/**") {
			prefix = strings.TrimSuffix(p, "**")
		} else {
			prefix = strings.TrimSuffix(p, "*")
		}
		// Count literal segments for specificity scoring.
		trimmed := strings.Trim(prefix, "/")
		litSegs := 0
		if trimmed != "" {
			litSegs = strings.Count(trimmed, "/") + 1
		}
		return compiledPattern{
			raw:              p,
			kind:             patternPrefixWildcard,
			prefix:           prefix,
			trailingWildcard: true,
			specificity:      (litSegs << 16) + len(prefix),
		}
	}

	// General segmented pattern (e.g. "/api/catalog/*/inventory", "/users/:id/posts/*").
	trimmed := strings.TrimPrefix(p, "/")
	trailing := false
	switch {
	case strings.HasSuffix(trimmed, "/**"):
		trailing = true
		trimmed = strings.TrimSuffix(trimmed, "/**")
	case strings.HasSuffix(trimmed, "/*"):
		trailing = true
		trimmed = strings.TrimSuffix(trimmed, "/*")
	case trimmed == "*", trimmed == "**":
		trailing = true
		trimmed = ""
	}

	var segs []segment
	litSegs := 0
	litChars := 0
	if trimmed != "" {
		parts := strings.Split(trimmed, "/")
		segs = make([]segment, len(parts))
		for i, part := range parts {
			if part == "*" || strings.HasPrefix(part, ":") {
				segs[i] = segment{wildcard: true}
			} else {
				segs[i] = segment{literal: part}
				litSegs++
				litChars += len(part)
			}
		}
	}

	kind := patternSegmented
	if trailing {
		kind = patternPrefixWildcard
	}
	return compiledPattern{
		raw:              p,
		kind:             kind,
		segments:         segs,
		trailingWildcard: trailing,
		specificity:      (litSegs << 16) + litChars,
	}
}

func hasInlineWildcard(p string) bool {
	base := p
	if strings.HasSuffix(base, "/**") {
		base = strings.TrimSuffix(base, "/**")
	} else if strings.HasSuffix(base, "/*") {
		base = strings.TrimSuffix(base, "/*")
	}
	return strings.ContainsAny(base, "*:")
}

// Match reports whether path matches this compiled pattern with zero heap allocations.
func (cp *compiledPattern) Match(path string) bool {
	switch cp.kind {
	case patternExact:
		return path == cp.raw
	case patternPrefixWildcard:
		if len(cp.segments) == 0 && cp.prefix != "" {
			// Pure prefix wildcard: "/api/catalog/*" has prefix "/api/catalog/".
			if cp.prefix == "/" {
				return strings.HasPrefix(path, "/")
			}
			return strings.HasPrefix(path, cp.prefix)
		}
		return matchSegmented(path, cp.segments, true)
	default:
		return matchSegmented(path, cp.segments, cp.trailingWildcard)
	}
}

// matchSegmented walks path segment-by-segment without allocating a slice.
func matchSegmented(path string, segs []segment, trailingWildcard bool) bool {
	if !strings.HasPrefix(path, "/") {
		return false
	}
	rem := path[1:]
	if len(segs) == 0 {
		return trailingWildcard
	}

	for i, seg := range segs {
		if rem == "" {
			return false
		}
		slash := strings.IndexByte(rem, '/')
		var cur string
		if slash == -1 {
			cur = rem
			rem = ""
		} else {
			cur = rem[:slash]
			rem = rem[slash+1:]
		}

		if cur == "" {
			return false
		}
		if !seg.wildcard && cur != seg.literal {
			return false
		}

		if i == len(segs)-1 {
			if trailingWildcard {
				// Must have a slash after the last matched segment (or remaining subpath).
				return slash != -1
			}
			return slash == -1
		}
	}
	return false
}

// CompiledRoute represents a single opt-in cached route with precompiled matchers.
type CompiledRoute struct {
	Config            config.RouteConfig
	pattern           compiledPattern
	excludes          []compiledPattern
	ignoreExactQuery  map[string]struct{}
	ignorePrefixQuery []string
}

// ShouldIgnoreQueryParam reports whether a query parameter name should be stripped from the cache key.
func (cr *CompiledRoute) ShouldIgnoreQueryParam(key string) bool {
	if len(cr.ignoreExactQuery) > 0 {
		if _, ok := cr.ignoreExactQuery[key]; ok {
			return true
		}
	}
	for _, pfx := range cr.ignorePrefixQuery {
		if strings.HasPrefix(key, pfx) {
			return true
		}
	}
	return false
}

type hostKind uint8

const (
	hostAny      hostKind = 0
	hostWildcard hostKind = 1
	hostExact    hostKind = 2
)

// CompiledUpstream represents a compiled backend target, its transport, and sorted cached routes.
type CompiledUpstream struct {
	Config     config.UpstreamConfig
	Transport  *http.Transport
	hostKind   hostKind
	hostMatch  string // exact host or suffix ".example.com" for "*.example.com"
	normPrefix string // "/" or "/api" (no trailing slash unless "/")
	routes     []*CompiledRoute
	routesByID map[string]*CompiledRoute
}

func (cu *CompiledUpstream) matchHost(reqHost string) bool {
	if cu.hostKind == hostAny {
		return true
	}
	h := normalizeHost(reqHost)
	switch cu.hostKind {
	case hostExact:
		return h == cu.hostMatch
	case hostWildcard:
		return strings.HasSuffix(h, cu.hostMatch) && len(h) > len(cu.hostMatch)
	default:
		return false
	}
}

func (cu *CompiledUpstream) matchPathPrefix(path string) bool {
	if cu.normPrefix == "/" {
		return strings.HasPrefix(path, "/")
	}
	if !strings.HasPrefix(path, cu.normPrefix) {
		return false
	}
	if len(path) == len(cu.normPrefix) {
		return true
	}
	return path[len(cu.normPrefix)] == '/'
}

// MatchRoute finds the most specific matching route under this upstream.
// Returns (nil, true) if the most specific matching route explicitly excluded the path.
// Returns (nil, false) if no cached route matched (strictly opt-in bypass).
func (cu *CompiledUpstream) MatchRoute(path string) (route *CompiledRoute, excluded bool) {
	for _, r := range cu.routes {
		if !r.pattern.Match(path) {
			continue
		}
		for i := range r.excludes {
			if r.excludes[i].Match(path) {
				return nil, true
			}
		}
		return r, false
	}
	return nil, false
}

// RewritePath returns the path to send upstream after applying strip_prefix if configured.
func (cu *CompiledUpstream) RewritePath(path string) string {
	if !cu.Config.StripPrefix || cu.normPrefix == "/" {
		return path
	}
	stripped := strings.TrimPrefix(path, cu.normPrefix)
	if stripped == "" {
		return "/"
	}
	if !strings.HasPrefix(stripped, "/") {
		return "/" + stripped
	}
	return stripped
}

// MatchResult describes how an incoming request should be handled.
type MatchResult struct {
	Upstream *CompiledUpstream
	Route    *CompiledRoute // nil means transparent proxy bypass (no caching)
	Excluded bool           // true if matched a route but hit an exclude rule
}

// Router routes incoming requests to upstreams and opt-in cached routes.
// It is immutable after construction and completely lock-free to read.
type Router struct {
	upstreams []*CompiledUpstream
	routes    map[string]*CompiledRoute
}

// New compiles a validated Config into an immutable Router with per-upstream HTTP transports.
func New(cfg *config.Config) *Router {
	upstreams := make([]*CompiledUpstream, 0, len(cfg.Upstreams))
	allRoutes := make(map[string]*CompiledRoute)

	for _, uCfg := range cfg.Upstreams {
		cu := compileUpstream(uCfg, cfg.Server.UpstreamTimeout.Duration)
		upstreams = append(upstreams, cu)
		for id, r := range cu.routesByID {
			allRoutes[id] = r
		}
	}

	// Sort upstreams by host specificity desc, then path prefix length desc.
	sort.SliceStable(upstreams, func(i, j int) bool {
		if upstreams[i].hostKind != upstreams[j].hostKind {
			return upstreams[i].hostKind > upstreams[j].hostKind
		}
		if len(upstreams[i].hostMatch) != len(upstreams[j].hostMatch) {
			return len(upstreams[i].hostMatch) > len(upstreams[j].hostMatch)
		}
		return len(upstreams[i].normPrefix) > len(upstreams[j].normPrefix)
	})

	return &Router{
		upstreams: upstreams,
		routes:    allRoutes,
	}
}

func compileUpstream(uCfg config.UpstreamConfig, responseHeaderTimeout time.Duration) *CompiledUpstream {
	hk := hostAny
	hm := ""
	if uCfg.Host != "" {
		if strings.HasPrefix(uCfg.Host, "*.") {
			hk = hostWildcard
			hm = strings.ToLower(uCfg.Host[1:]) // ".example.com"
		} else {
			hk = hostExact
			hm = normalizeHost(uCfg.Host)
		}
	}

	normPrefix := strings.TrimRight(uCfg.PathPrefix, "/")
	if normPrefix == "" {
		normPrefix = "/"
	}

	routes := make([]*CompiledRoute, 0, len(uCfg.Routes))
	routesByID := make(map[string]*CompiledRoute, len(uCfg.Routes))
	for _, rCfg := range uCfg.Routes {
		cr := compileRoute(rCfg)
		routes = append(routes, cr)
		routesByID[rCfg.ID] = cr
	}

	// Sort routes by descending specificity: exact > segmented > prefix wildcard.
	sort.SliceStable(routes, func(i, j int) bool {
		if routes[i].pattern.kind != routes[j].pattern.kind {
			return routes[i].pattern.kind > routes[j].pattern.kind
		}
		return routes[i].pattern.specificity > routes[j].pattern.specificity
	})

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          uCfg.MaxIdleConns,
		MaxIdleConnsPerHost:   uCfg.MaxIdleConns,
		IdleConnTimeout:       uCfg.IdleConnTimeout.Duration,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		// DisableCompression ensures the proxy never transparently requests or
		// strips gzip behind the client's back, preserving exact wire encodings.
		DisableCompression: true,
	}

	return &CompiledUpstream{
		Config:     uCfg,
		Transport:  transport,
		hostKind:   hk,
		hostMatch:  hm,
		normPrefix: normPrefix,
		routes:     routes,
		routesByID: routesByID,
	}
}

func compileRoute(rCfg config.RouteConfig) *CompiledRoute {
	excludes := make([]compiledPattern, len(rCfg.Exclude))
	for i, ex := range rCfg.Exclude {
		excludes[i] = compilePattern(ex)
	}

	var exactIgnore map[string]struct{}
	var prefixIgnore []string
	for _, q := range rCfg.IgnoreQueryParams {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		if strings.HasSuffix(q, "*") {
			prefixIgnore = append(prefixIgnore, strings.TrimSuffix(q, "*"))
		} else {
			if exactIgnore == nil {
				exactIgnore = make(map[string]struct{})
			}
			exactIgnore[q] = struct{}{}
		}
	}

	return &CompiledRoute{
		Config:            rCfg,
		pattern:           compilePattern(rCfg.Path),
		excludes:          excludes,
		ignoreExactQuery:  exactIgnore,
		ignorePrefixQuery: prefixIgnore,
	}
}

// Match selects the best upstream and (if opt-in configured and not excluded) cached route.
func (r *Router) Match(host, path string) (MatchResult, bool) {
	for _, u := range r.upstreams {
		if !u.matchHost(host) || !u.matchPathPrefix(path) {
			continue
		}
		route, excluded := u.MatchRoute(path)
		return MatchResult{
			Upstream: u,
			Route:    route,
			Excluded: excluded,
		}, true
	}
	return MatchResult{}, false
}

// RouteByID looks up a compiled route by its unique ID ("upstream:path").
func (r *Router) RouteByID(id string) (*CompiledRoute, bool) {
	cr, ok := r.routes[id]
	return cr, ok
}

// CloseIdleConnections releases idle upstream keep-alive sockets (used on reload/shutdown).
func (r *Router) CloseIdleConnections() {
	for _, u := range r.upstreams {
		u.Transport.CloseIdleConnections()
	}
}

// normalizeHost strips an optional port and lowercases host cleanly.
func normalizeHost(h string) string {
	// Strip port if present without failing on bare hosts or IPv6 literals.
	if strings.HasPrefix(h, "[") {
		if idx := strings.LastIndexByte(h, ']'); idx != -1 {
			h = h[1:idx]
		}
	} else if colon := strings.LastIndexByte(h, ':'); colon != -1 {
		h = h[:colon]
	}
	// Fast check: avoid allocating if already lowercase.
	for i := 0; i < len(h); i++ {
		c := h[i]
		if c >= 'A' && c <= 'Z' {
			return strings.ToLower(h)
		}
	}
	return h
}
