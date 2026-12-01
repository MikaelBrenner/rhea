package proxy

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// Pre-allocated 1-element slices (len==cap==1) avoid heap allocations when setting
// X-Cache and Age headers on every cache hit.
var (
	xCacheHit    = []string{"HIT"}
	xCacheMiss   = []string{"MISS"}
	xCacheStale  = []string{"STALE"}
	xCacheBypass = []string{"BYPASS"}

	ageHeaderSlices [3601][]string
)

func init() {
	for i := range ageHeaderSlices {
		ageHeaderSlices[i] = []string{strconv.Itoa(i)}
	}
}

func formatAgeSlice(seconds int64) []string {
	if seconds <= 0 {
		return ageHeaderSlices[0]
	}
	if seconds < int64(len(ageHeaderSlices)) {
		return ageHeaderSlices[seconds]
	}
	return []string{strconv.FormatInt(seconds, 10)}
}

// Standard RFC 9110 hop-by-hop headers (canonicalized).
var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Proxy-Connection":    {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

// sanitizeHeaders clones src while stripping all hop-by-hop headers (including any
// headers dynamically nominated in the Connection header) and clipping every value slice
// to len==cap so cached slices can be safely shared across concurrent responses.
func sanitizeHeaders(src http.Header) http.Header {
	var dynamicHop map[string]struct{}
	if connVals := src.Values("Connection"); len(connVals) > 0 {
		dynamicHop = make(map[string]struct{})
		for _, cv := range connVals {
			for _, token := range strings.Split(cv, ",") {
				if t := strings.TrimSpace(token); t != "" {
					dynamicHop[http.CanonicalHeaderKey(t)] = struct{}{}
				}
			}
		}
	}

	dst := make(http.Header, len(src))
	for k, vv := range src {
		if _, hop := hopByHopHeaders[k]; hop {
			continue
		}
		if dynamicHop != nil {
			if _, hop := dynamicHop[k]; hop {
				continue
			}
		}
		cp := make([]string, len(vv))
		copy(cp, vv)
		dst[k] = cp
	}
	return dst
}

// copyRequestHeaders copies non-hop-by-hop request headers onto dst.
func copyRequestHeaders(dst, src http.Header) {
	var dynamicHop map[string]struct{}
	if connVals := src.Values("Connection"); len(connVals) > 0 {
		dynamicHop = make(map[string]struct{})
		for _, cv := range connVals {
			for _, token := range strings.Split(cv, ",") {
				if t := strings.TrimSpace(token); t != "" {
					dynamicHop[http.CanonicalHeaderKey(t)] = struct{}{}
				}
			}
		}
	}

	for k, vv := range src {
		if _, hop := hopByHopHeaders[k]; hop {
			continue
		}
		if dynamicHop != nil {
			if _, hop := dynamicHop[k]; hop {
				continue
			}
		}
		cp := make([]string, len(vv))
		copy(cp, vv)
		dst[k] = cp
	}
}

// setForwardedHeaders populates X-Forwarded-For, X-Forwarded-Host, and X-Forwarded-Proto.
func setForwardedHeaders(dst http.Header, inReq *http.Request) {
	if clientIP, _, err := net.SplitHostPort(inReq.RemoteAddr); err == nil && clientIP != "" {
		if prior := dst.Values("X-Forwarded-For"); len(prior) > 0 {
			dst.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+clientIP)
		} else {
			dst.Set("X-Forwarded-For", clientIP)
		}
	}
	if inReq.Host != "" && dst.Get("X-Forwarded-Host") == "" {
		dst.Set("X-Forwarded-Host", inReq.Host)
	}
	if dst.Get("X-Forwarded-Proto") == "" {
		if inReq.TLS != nil {
			dst.Set("X-Forwarded-Proto", "https")
		} else {
			dst.Set("X-Forwarded-Proto", "http")
		}
	}
}

// hasCacheControlDirective reports whether header contains any of the specified
// RFC 9111 Cache-Control directives (case-insensitive, ignoring optional "=value").
func hasCacheControlDirective(header string, targets ...string) bool {
	if header == "" {
		return false
	}
	rem := header
	for rem != "" {
		var part string
		if comma := strings.IndexByte(rem, ','); comma >= 0 {
			part = rem[:comma]
			rem = rem[comma+1:]
		} else {
			part = rem
			rem = ""
		}
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			part = strings.TrimSpace(part[:eq])
		}
		for _, t := range targets {
			if strings.EqualFold(part, t) {
				return true
			}
		}
	}
	return false
}
