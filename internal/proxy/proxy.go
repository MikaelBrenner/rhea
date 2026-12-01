package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/MikaelBrenner/rhea/internal/cache"
	"github.com/MikaelBrenner/rhea/internal/router"
)

const (
	headerXCache      = "X-Cache"
	headerAge         = "Age"
	maxConcurrentSWR  = 256
	defaultPoolBufCap = 32 * 1024
)

type runtimeState struct {
	router          *router.Router
	maxBodySize     int64
	upstreamTimeout time.Duration
}

type fetchResult struct {
	entry    *cache.Entry
	cached   bool
	tooLarge bool
}

// upstreamReqSnapshot captures immutable outbound request data so async SWR refreshes
// can safely outlive the triggering client's http.Request.
type upstreamReqSnapshot struct {
	method  string
	host    string
	rawPath string
	rawURL  *url.URL
	headers http.Header
}

// byteSlicePool implements httputil.BufferPool for zero-churn direct streaming.
type byteSlicePool struct {
	pool sync.Pool
}

func newByteSlicePool() *byteSlicePool {
	return &byteSlicePool{
		pool: sync.Pool{
			New: func() any {
				b := make([]byte, defaultPoolBufCap)
				return &b
			},
		},
	}
}

func (p *byteSlicePool) Get() []byte {
	return *(p.pool.Get().(*[]byte))
}

func (p *byteSlicePool) Put(b []byte) {
	if cap(b) >= defaultPoolBufCap {
		b = b[:defaultPoolBufCap]
		p.pool.Put(&b)
	}
}

// Handler is rhea's core HTTP reverse proxy with high-throughput in-memory caching,
// stale-while-revalidate (SWR), and singleflight miss coalescing.
type Handler struct {
	state atomic.Pointer[runtimeState]
	store *cache.Store
	log   *slog.Logger

	baseCtx context.Context
	clock   func() time.Time

	sfMiss      singleflight.Group
	swrInFlight sync.Map
	swrSem      chan struct{}
	swrWG       sync.WaitGroup

	bodyBufPool sync.Pool
	copyBufPool *byteSlicePool
}

// Options configures a new proxy Handler.
type Options struct {
	BaseContext     context.Context
	Router          *router.Router
	Store           *cache.Store
	MaxBodySize     int64
	UpstreamTimeout time.Duration
	Logger          *slog.Logger
	Clock           func() time.Time
}

// NewHandler creates a ready-to-serve proxy Handler.
func NewHandler(opts Options) *Handler {
	baseCtx := opts.BaseContext
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	clk := opts.Clock
	if clk == nil {
		clk = time.Now
	}
	maxBody := opts.MaxBodySize
	if maxBody <= 0 {
		maxBody = 10 * 1024 * 1024
	}
	timeout := opts.UpstreamTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	h := &Handler{
		store:       opts.Store,
		log:         logger,
		baseCtx:     baseCtx,
		clock:       clk,
		swrSem:      make(chan struct{}, maxConcurrentSWR),
		copyBufPool: newByteSlicePool(),
		bodyBufPool: sync.Pool{
			New: func() any {
				return bytes.NewBuffer(make([]byte, 0, defaultPoolBufCap))
			},
		},
	}
	h.state.Store(&runtimeState{
		router:          opts.Router,
		maxBodySize:     maxBody,
		upstreamTimeout: timeout,
	})
	return h
}

// SwapRuntime atomically replaces the active router and timeout/size settings for zero-downtime hot-reload.
// Returns the previous Router so the caller can release idle connections.
func (h *Handler) SwapRuntime(rt *router.Router, maxBodySize int64, upstreamTimeout time.Duration) *router.Router {
	prev := h.state.Swap(&runtimeState{
		router:          rt,
		maxBodySize:     maxBodySize,
		upstreamTimeout: upstreamTimeout,
	})
	if prev != nil {
		return prev.router
	}
	return nil
}

// WaitBackground waits for any in-flight asynchronous SWR refreshes to finish (used on graceful shutdown).
func (h *Handler) WaitBackground() {
	h.swrWG.Wait()
}

// ServeHTTP handles every incoming HTTP/1.1 or HTTP/2 request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	st := h.state.Load()
	match, ok := st.router.Match(r.Host, r.URL.Path)
	if !ok {
		http.Error(w, "no matching upstream configured", http.StatusNotFound)
		return
	}

	route := match.Route
	if route == nil || !isRequestCacheable(r, route) {
		h.store.RecordBypass()
		emitHeaders := true
		if route != nil {
			emitHeaders = route.Config.EmitCacheHeaders()
		}
		h.proxyDirect(w, r, match.Upstream, emitHeaders)
		return
	}

	keyBuf := cache.AcquireKeyBuf()
	host, normQuery := cache.AppendKey(keyBuf, cache.KeySpec{
		RouteID:          route.Config.ID,
		VaryHeaders:      route.Config.VaryHeaders,
		IgnoreQueryParam: route.ShouldIgnoreQueryParam,
	}, r)

	now := h.clock()
	entry, entryState := h.store.GetBytes(keyBuf.Bytes(), now)

	if entryState == cache.StateFresh {
		cache.ReleaseKeyBuf(keyBuf)
		h.store.RecordHitEntry(entry)
		writeCachedResponse(w, r.Method, entry, xCacheHit, now, route.Config.EmitCacheHeaders())
		return
	}

	// Only materialize heap string key on STALE or MISS.
	bk := cache.BuiltKey{
		Key:   keyBuf.String(),
		Host:  host,
		Query: normQuery,
	}
	cache.ReleaseKeyBuf(keyBuf)

	if entryState == cache.StateStale {
		h.store.RecordStaleHitEntry(entry)
		snap := snapshotRequest(r, match.Upstream)
		h.triggerSWR(bk, snap, match.Upstream, route, st.maxBodySize, st.upstreamTimeout)
		writeCachedResponse(w, r.Method, entry, xCacheStale, now, route.Config.EmitCacheHeaders())
		return
	}

	// Cache MISS or hard-expired: coalesce concurrent origin fetches via singleflight.
	h.store.RecordMiss(route.Config.ID)
	snap := snapshotRequest(r, match.Upstream)

	ch := h.sfMiss.DoChan(bk.Key, func() (any, error) {
		ctx, cancel := context.WithTimeout(h.baseCtx, st.upstreamTimeout)
		defer cancel()
		return h.fetchAndMaybeStore(ctx, bk, snap, match.Upstream, route, st.maxBodySize)
	})

	select {
	case <-r.Context().Done():
		// Client disconnected; do not cancel the shared singleflight upstream fetch.
		return
	case res := <-ch:
		if res.Err != nil {
			h.writeUpstreamError(w, match.Upstream.Config.Name, r.URL.Path, res.Err)
			return
		}
		fr := res.Val.(fetchResult)
		if fr.tooLarge {
			h.store.RecordBypass()
			h.proxyDirect(w, r, match.Upstream, route.Config.EmitCacheHeaders())
			return
		}
		xCache := xCacheBypass
		if fr.cached {
			xCache = xCacheMiss
		}
		writeCachedResponse(w, r.Method, fr.entry, xCache, now, route.Config.EmitCacheHeaders())
	}
}

func isRequestCacheable(r *http.Request, route *router.CompiledRoute) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	hdr := r.Header
	if len(hdr["Range"]) > 0 {
		return false
	}
	if !route.Config.AllowWithAuth && len(hdr["Authorization"]) > 0 {
		return false
	}
	if !route.Config.AllowWithCookies && len(hdr["Cookie"]) > 0 {
		return false
	}
	if !route.Config.IgnoreUpstreamCacheControl {
		if cc := hdr["Cache-Control"]; len(cc) > 0 && hasCacheControlDirective(cc[0], "no-store") {
			return false
		}
	}
	return true
}

func snapshotRequest(r *http.Request, upstream *router.CompiledUpstream) upstreamReqSnapshot {
	target := upstream.Config.TargetURL
	outURL := &url.URL{
		Scheme:   target.Scheme,
		Host:     target.Host,
		Path:     singleJoiningSlash(target.Path, upstream.RewritePath(r.URL.Path)),
		RawQuery: r.URL.RawQuery,
	}

	hdrs := make(http.Header, len(r.Header)+3)
	copyRequestHeaders(hdrs, r.Header)
	setForwardedHeaders(hdrs, r)

	outHost := target.Host
	if upstream.Config.PreserveHost && r.Host != "" {
		outHost = r.Host
	}

	return upstreamReqSnapshot{
		method:  r.Method,
		host:    outHost,
		rawPath: r.URL.Path,
		rawURL:  outURL,
		headers: hdrs,
	}
}

func (h *Handler) triggerSWR(
	bk cache.BuiltKey,
	snap upstreamReqSnapshot,
	upstream *router.CompiledUpstream,
	route *router.CompiledRoute,
	maxBodySize int64,
	timeout time.Duration,
) {
	if _, alreadyRunning := h.swrInFlight.LoadOrStore(bk.Key, struct{}{}); alreadyRunning {
		return
	}
	select {
	case h.swrSem <- struct{}{}:
	default:
		// Concurrency cap reached; skip this background refresh and let a later request try.
		h.swrInFlight.Delete(bk.Key)
		return
	}

	h.swrWG.Add(1)
	go func() {
		defer h.swrWG.Done()
		defer func() { <-h.swrSem }()
		defer h.swrInFlight.Delete(bk.Key)

		h.store.RecordRevalidation()
		ctx, cancel := context.WithTimeout(h.baseCtx, timeout)
		defer cancel()

		if _, err := h.fetchAndMaybeStore(ctx, bk, snap, upstream, route, maxBodySize); err != nil {
			h.store.RecordRevalidationError()
			h.log.Warn("background SWR revalidation failed",
				"upstream", upstream.Config.Name,
				"route", route.Config.ID,
				"path", snap.rawPath,
				"error", err,
			)
		}
	}()
}

func (h *Handler) fetchAndMaybeStore(
	ctx context.Context,
	bk cache.BuiltKey,
	snap upstreamReqSnapshot,
	upstream *router.CompiledUpstream,
	route *router.CompiledRoute,
	maxBodySize int64,
) (fetchResult, error) {
	outReq, err := http.NewRequestWithContext(ctx, snap.method, snap.rawURL.String(), nil)
	if err != nil {
		return fetchResult{}, err
	}
	outReq.Host = snap.host
	outReq.Header = snap.headers.Clone()

	resp, err := upstream.Transport.RoundTrip(outReq)
	if err != nil {
		return fetchResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	// Fast guard: never allocate memory for responses known to exceed max_body_size.
	if resp.ContentLength > maxBodySize {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fetchResult{tooLarge: true}, nil
	}

	buf := h.bodyBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		// Avoid retaining huge buffers permanently in the sync.Pool.
		if buf.Cap() <= 256*1024 {
			h.bodyBufPool.Put(buf)
		}
	}()

	if resp.ContentLength > 0 && resp.ContentLength <= 256*1024 {
		buf.Grow(int(resp.ContentLength))
	}

	limited := io.LimitReader(resp.Body, maxBodySize+1)
	if _, err := buf.ReadFrom(limited); err != nil {
		return fetchResult{}, err
	}
	if int64(buf.Len()) > maxBodySize {
		return fetchResult{tooLarge: true}, nil
	}

	// Copy body into an exact-sized immutable slice so pooled buffer can be reused safely.
	var body []byte
	if buf.Len() > 0 {
		body = make([]byte, buf.Len())
		copy(body, buf.Bytes())
	}

	headers := sanitizeHeaders(resp.Header)
	if snap.method != http.MethodHead {
		headers.Set("Content-Length", strconv.Itoa(len(body)))
	}

	now := h.clock()
	entry := &cache.Entry{
		Key:        bk.Key,
		RouteID:    route.Config.ID,
		Upstream:   upstream.Config.Name,
		Host:       bk.Host,
		Path:       snap.rawPath,
		Query:      bk.Query,
		StatusCode: resp.StatusCode,
		Headers:    headers,
		Body:       body,
		StoredAt:   now,
		FreshUntil: now.Add(route.Config.TTL.Duration),
		StaleUntil: now.Add(route.Config.TTL.Duration + route.Config.StaleTTL.Duration),
	}
	entry.SizeBytes = entry.ComputeSize()

	cacheable := isResponseCacheable(resp, route)
	stored := false
	if cacheable {
		stored = h.store.Set(entry)
	}

	return fetchResult{
		entry:  entry,
		cached: stored,
	}, nil
}

func isResponseCacheable(resp *http.Response, route *router.CompiledRoute) bool {
	if !route.Config.IsCacheableStatus(resp.StatusCode) {
		return false
	}
	if !route.Config.AllowWithCookies && len(resp.Header.Values("Set-Cookie")) > 0 {
		return false
	}
	if !route.Config.IgnoreUpstreamCacheControl {
		if hasCacheControlDirective(resp.Header.Get("Cache-Control"), "no-store", "private") {
			return false
		}
	}
	return true
}

// writeCachedResponse writes an immutable cache Entry onto w with zero heap allocations on HIT.
func writeCachedResponse(w http.ResponseWriter, method string, entry *cache.Entry, xCache []string, now time.Time, emitCacheHeaders bool) {
	dst := w.Header()
	// Entry.Headers slices have len==cap, making direct slice assignment safe and zero-alloc.
	for k, vv := range entry.Headers {
		dst[k] = vv
	}
	if emitCacheHeaders {
		dst[headerXCache] = xCache
		if len(xCache) > 0 && (xCache[0] == "HIT" || xCache[0] == "STALE") {
			dst[headerAge] = formatAgeSlice(entry.AgeSeconds(now))
		}
	}
	w.WriteHeader(entry.StatusCode)
	if method != http.MethodHead && len(entry.Body) > 0 {
		_, _ = w.Write(entry.Body)
	}
}

// proxyDirect streams non-cached requests transparently to upstream (supports all HTTP methods,
// large streaming payloads, chunked responses, and WebSocket upgrades).
func (h *Handler) proxyDirect(w http.ResponseWriter, r *http.Request, upstream *router.CompiledUpstream, emitCacheHeaders bool) {
	target := upstream.Config.TargetURL
	rp := &httputil.ReverseProxy{
		Transport:  upstream.Transport,
		BufferPool: h.copyBufPool,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = singleJoiningSlash(target.Path, upstream.RewritePath(pr.In.URL.Path))
			pr.Out.URL.RawPath = ""
			pr.SetXForwarded()
			if upstream.Config.PreserveHost && pr.In.Host != "" {
				pr.Out.Host = pr.In.Host
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if emitCacheHeaders {
				resp.Header.Set(headerXCache, "BYPASS")
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			h.writeUpstreamError(rw, upstream.Config.Name, req.URL.Path, err)
		},
	}
	rp.ServeHTTP(w, r)
}

func (h *Handler) writeUpstreamError(w http.ResponseWriter, upstreamName, path string, err error) {
	status := http.StatusBadGateway
	msg := "bad gateway"
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		status = http.StatusGatewayTimeout
		msg = "gateway timeout"
	}
	h.log.Warn("upstream request failed",
		"upstream", upstreamName,
		"path", path,
		"status", status,
		"error", err,
	)
	http.Error(w, msg, status)
}

func singleJoiningSlash(a, b string) string {
	if a == "" || a == "/" {
		if b == "" {
			return "/"
		}
		if b[0] != '/' {
			return "/" + b
		}
		return b
	}
	aslash := a[len(a)-1] == '/'
	bslash := len(b) > 0 && b[0] == '/'
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	default:
		return a + b
	}
}
