package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MikaelBrenner/rhea/internal/config"
)

func TestServerHotReloadSelectiveFlushAndFileWatch(t *testing.T) {
	var hitsA, hitsB atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/a/") {
			_, _ = fmt.Fprintf(w, "a-%d", hitsA.Add(1))
			return
		}
		_, _ = fmt.Fprintf(w, "b-%d", hitsB.Add(1))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "rhea.toml")
	v1TOML := fmt.Sprintf(`
[server]
listen = "127.0.0.1:0"

[admin]
listen = "127.0.0.1:0"
bearer_token = "tok1"

[reload]
watch_file = true

[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/a/*"
  ttl = "60s"
  [[upstreams.routes]]
  path = "/b/*"
  ttl = "60s"
`, upstream.URL)

	if err := os.WriteFile(cfgPath, []byte(v1TOML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(cfgPath, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	proxyURL := "http://" + srv.ProxyAddr()
	adminURL := "http://" + srv.AdminAddr()

	// Warm both /a/1 and /b/1.
	mustGet := func(url string) (string, string) {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(b), resp.Header.Get("X-Cache")
	}

	bA, xcA := mustGet(proxyURL + "/a/1")
	bB, xcB := mustGet(proxyURL + "/b/1")
	if bA != "a-1" || xcA != "MISS" || bB != "b-1" || xcB != "MISS" {
		t.Fatalf("warmup mismatch: a=(%s,%s) b=(%s,%s)", bA, xcA, bB, xcB)
	}

	// Write invalid config -> Reload must fail and keep existing cache untouched!
	if err := os.WriteFile(cfgPath, []byte(`invalid = [toml`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Reload(); err == nil {
		t.Fatal("expected error reloading invalid TOML")
	}
	if body, xc := mustGet(proxyURL + "/a/1"); body != "a-1" || xc != "HIT" {
		t.Fatalf("expected warm cache intact after failed reload, got (%s, %s)", body, xc)
	}

	// Modify ONLY route /b/* TTL and rotate bearer_token -> /a/* MUST stay warm, /b/* MUST flush!
	v2TOML := fmt.Sprintf(`
[server]
listen = "127.0.0.1:0"

[admin]
listen = "127.0.0.1:0"
bearer_token = "tok2"

[reload]
watch_file = true

[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/a/*"
  ttl = "60s"
  [[upstreams.routes]]
  path = "/b/*"
  ttl = "120s"
`, upstream.URL)

	if err := os.WriteFile(cfgPath, []byte(v2TOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Wait for fsnotify debounced reload to rotate admin token and flush /b/*.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, adminURL+"/stats", nil)
		req.Header.Set("Authorization", "Bearer tok2")
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			break
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Verify /a/1 stayed warm (HIT, a-1) and /b/1 was surgically flushed (MISS, b-2)!
	if body, xc := mustGet(proxyURL + "/a/1"); body != "a-1" || xc != "HIT" {
		t.Fatalf("unchanged route /a/1 should stay warm HIT a-1, got (%s, %s)", body, xc)
	}
	if body, xc := mustGet(proxyURL + "/b/1"); body != "b-2" || xc != "MISS" {
		t.Fatalf("changed route /b/1 should be flushed MISS b-2, got (%s, %s)", body, xc)
	}

	// Verify POST /purge via rotated admin token works end-to-end.
	reqPurge, _ := http.NewRequest(http.MethodPost, adminURL+"/purge", strings.NewReader(`{"prefix":"/a/"}`))
	reqPurge.Header.Set("Authorization", "Bearer tok2")
	respP, err := http.DefaultClient.Do(reqPurge)
	if err != nil {
		t.Fatal(err)
	}
	var pr struct {
		Purged int `json:"purged"`
	}
	_ = json.NewDecoder(respP.Body).Decode(&pr)
	respP.Body.Close()
	if respP.StatusCode != http.StatusOK || pr.Purged != 1 {
		t.Fatalf("admin purge failed: status=%d purged=%d", respP.StatusCode, pr.Purged)
	}
}

func TestServerStaticTLSAndCertReload(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secure-hello"))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	writeSelfSignedCert(t, certPath, keyPath, "rhea-v1")

	cfgPath := filepath.Join(dir, "rhea.toml")
	cfgTOML := fmt.Sprintf(`
[server]
listen = "127.0.0.1:0"

[server.tls]
enabled = true
cert_file = %q
key_file = %q

[admin]
enabled = false

[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/hello"
  ttl = "60s"
`, certPath, keyPath, upstream.URL)

	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := New(cfgPath, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test cert
		},
	}
	defer client.CloseIdleConnections()

	resp, err := client.Get("https://" + srv.ProxyAddr() + "/hello")
	if err != nil {
		t.Fatalf("HTTPS GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "secure-hello" || resp.TLS == nil || resp.TLS.PeerCertificates[0].Subject.CommonName != "rhea-v1" {
		t.Fatalf("unexpected HTTPS response: body=%q cn=%v", body, resp.TLS)
	}

	// Replace certificate on disk and hot-reload -> new TLS handshake serves rhea-v2 without restart!
	writeSelfSignedCert(t, certPath, keyPath, "rhea-v2")
	if _, err := srv.Reload(); err != nil {
		t.Fatalf("TLS cert reload failed: %v", err)
	}

	client2 := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test cert
		},
	}
	defer client2.CloseIdleConnections()
	resp2, err := client2.Get("https://" + srv.ProxyAddr() + "/hello")
	if err != nil {
		t.Fatalf("HTTPS GET after cert reload failed: %v", err)
	}
	resp2.Body.Close()
	if resp2.TLS.PeerCertificates[0].Subject.CommonName != "rhea-v2" {
		t.Fatalf("expected reloaded cert CN rhea-v2, got %q", resp2.TLS.PeerCertificates[0].Subject.CommonName)
	}
	if resp2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("expected warm cache HIT across TLS cert reload, got %q", resp2.Header.Get("X-Cache"))
	}
}

func writeSelfSignedCert(t *testing.T, certPath, keyPath, commonName string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}
