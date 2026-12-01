package cache

import (
	"bytes"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// KeySpec configures how a request is normalized into a cache key.
type KeySpec struct {
	RouteID          string
	VaryHeaders      []string
	IgnoreQueryParam func(key string) bool
}

var keyBufPool = sync.Pool{
	New: func() any {
		b := bytes.NewBuffer(make([]byte, 0, 256))
		return b
	},
}

// BuiltKey holds the canonical cache key plus normalized components used for admin purging.
type BuiltKey struct {
	Key   string
	Host  string
	Query string
}

// BuildKey produces a collision-free canonical cache key from the request and route spec.
// Key layout (delimited by \x00):
// routeID \x00 method \x00 host \x00 path \x00 normalizedQuery \x00 normalizedAcceptEncoding [\x00 varyVal...]
func BuildKey(spec KeySpec, r *http.Request) BuiltKey {
	buf := keyBufPool.Get().(*bytes.Buffer)
	defer keyBufPool.Put(buf)

	host, normQuery := AppendKey(buf, spec, r)
	return BuiltKey{
		Key:   buf.String(),
		Host:  host,
		Query: normQuery,
	}
}

// AcquireKeyBuf borrows a reusable key assembly buffer from the pool.
func AcquireKeyBuf() *bytes.Buffer {
	buf := keyBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// ReleaseKeyBuf returns a key assembly buffer to the pool.
func ReleaseKeyBuf(buf *bytes.Buffer) {
	if buf.Cap() <= 16*1024 {
		keyBufPool.Put(buf)
	}
}

// AppendKey writes the canonical cache key into buf with zero allocations on the common fast path
// (no query string, lowercase host, common Accept-Encoding, and no vary_headers).
// Returns the normalized host and normalized query string.
func AppendKey(buf *bytes.Buffer, spec KeySpec, r *http.Request) (host string, normQuery string) {
	buf.Reset()

	host = lowerFast(r.Host)
	if r.URL.RawQuery != "" {
		normQuery = NormalizeQuery(r.URL.RawQuery, spec.IgnoreQueryParam)
	}
	var aeHeader string
	if vv := r.Header["Accept-Encoding"]; len(vv) > 0 {
		aeHeader = vv[0]
	}
	ae := NormalizeAcceptEncoding(aeHeader)

	buf.WriteString(spec.RouteID)
	buf.WriteByte(0)
	buf.WriteString(r.Method)
	buf.WriteByte(0)
	buf.WriteString(host)
	buf.WriteByte(0)
	buf.WriteString(r.URL.Path)
	buf.WriteByte(0)
	buf.WriteString(normQuery)
	buf.WriteByte(0)
	buf.WriteString(ae)

	for _, h := range spec.VaryHeaders {
		buf.WriteByte(0)
		vals := r.Header[h]
		for i, v := range vals {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(strings.TrimSpace(v))
		}
	}

	return host, normQuery
}

// NormalizeQuery parses rawQuery, strips ignored parameter names, sorts keys and values,
// and returns a deterministic URL-encoded query string.
func NormalizeQuery(rawQuery string, ignore func(key string) bool) string {
	if rawQuery == "" {
		return ""
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		// Fall back to raw query on malformed escape sequences so we never silently collide.
		return rawQuery
	}

	keys := make([]string, 0, len(values))
	for k := range values {
		if ignore != nil && ignore(k) {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)

	var sb strings.Builder
	for i, k := range keys {
		vs := values[k]
		if len(vs) > 1 {
			sort.Strings(vs)
		}
		ek := url.QueryEscape(k)
		for j, v := range vs {
			if i > 0 || j > 0 {
				sb.WriteByte('&')
			}
			sb.WriteString(ek)
			sb.WriteByte('=')
			sb.WriteString(url.QueryEscape(v))
		}
	}
	return sb.String()
}

// NormalizeAcceptEncoding collapses equivalent Accept-Encoding headers into a canonical
// sorted token string (covering br, deflate, gzip, zstd) while respecting q=0 rejections.
// Common browser/client headers resolve via fast precomputed string constants with zero allocs.
func NormalizeAcceptEncoding(header string) string {
	if header == "" {
		return ""
	}
	// Ultra-fast common literal matches.
	switch header {
	case "gzip":
		return "gzip"
	case "gzip, deflate, br":
		return "br,deflate,gzip"
	case "gzip, deflate, br, zstd":
		return "br,deflate,gzip,zstd"
	case "br, gzip":
		return "br,gzip"
	case "gzip, br":
		return "br,gzip"
	case "gzip, deflate":
		return "deflate,gzip"
	case "identity":
		return ""
	}

	const (
		bitBr      uint8 = 1 << 0
		bitDeflate uint8 = 1 << 1
		bitGzip    uint8 = 1 << 2
		bitZstd    uint8 = 1 << 3
	)
	var mask uint8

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

		token := part
		qPositive := true
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			token = strings.TrimSpace(part[:semi])
			params := strings.TrimSpace(part[semi+1:])
			qPositive = parseQPositive(params)
		}
		if !qPositive {
			continue
		}

		switch {
		case strings.EqualFold(token, "br"):
			mask |= bitBr
		case strings.EqualFold(token, "deflate"):
			mask |= bitDeflate
		case strings.EqualFold(token, "gzip"), strings.EqualFold(token, "x-gzip"):
			mask |= bitGzip
		case strings.EqualFold(token, "zstd"):
			mask |= bitZstd
		}
	}

	// Lookup table indexed by the 4-bit encoding mask -> zero allocations.
	return encodingMasks[mask]
}

var encodingMasks = [16]string{
	0b0000: "",
	0b0001: "br",
	0b0010: "deflate",
	0b0011: "br,deflate",
	0b0100: "gzip",
	0b0101: "br,gzip",
	0b0110: "deflate,gzip",
	0b0111: "br,deflate,gzip",
	0b1000: "zstd",
	0b1001: "br,zstd",
	0b1010: "deflate,zstd",
	0b1011: "br,deflate,zstd",
	0b1100: "gzip,zstd",
	0b1101: "br,gzip,zstd",
	0b1110: "deflate,gzip,zstd",
	0b1111: "br,deflate,gzip,zstd",
}

func parseQPositive(params string) bool {
	// Parse semicolon-separated parameters looking for q=<float>.
	rem := params
	for rem != "" {
		var p string
		if semi := strings.IndexByte(rem, ';'); semi >= 0 {
			p = rem[:semi]
			rem = rem[semi+1:]
		} else {
			p = rem
			rem = ""
		}
		p = strings.TrimSpace(p)
		if len(p) >= 2 && (p[0] == 'q' || p[0] == 'Q') && p[1] == '=' {
			q, err := strconv.ParseFloat(strings.TrimSpace(p[2:]), 64)
			if err != nil {
				return true
			}
			return q > 0
		}
	}
	return true
}

func lowerFast(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}
