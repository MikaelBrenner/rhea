package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MikaelBrenner/rhea/internal/config"
	"github.com/MikaelBrenner/rhea/internal/server"
)

type runResult struct {
	name       string
	requests   int64
	errors     int64
	originHits int64
	duration   time.Duration
	rps        float64
	p50        time.Duration
	p95        time.Duration
	p99        time.Duration
}

func main() {
	var (
		duration    = flag.Duration("duration", 5*time.Second, "duration per scenario")
		concurrency = flag.Int("concurrency", 32, "number of concurrent HTTP workers")
		bodyBytes   = flag.Int("body-bytes", 4096, "response payload size in bytes")
		originDelay = flag.Duration("origin-delay", 10*time.Millisecond, "simulated upstream processing delay for realistic API scenario")
	)
	flag.Parse()

	payload := bytes.Repeat([]byte("a"), *bodyBytes)

	fmt.Printf("rhea HTTP Load Benchmark (concurrency=%d, duration=%s, payload=%dB)\n\n",
		*concurrency, *duration, *bodyBytes)

	// Scenario 1: Realistic backend with simulated processing latency (e.g., DB/JSON render).
	fmt.Printf("### Scenario 1: Upstream with %s processing latency\n", *originDelay)
	directSlow, rheaSlow := runPair(*duration, *concurrency, *originDelay, payload)
	printComparison(directSlow, rheaSlow)

	// Scenario 2: Zero-delay in-memory upstream (measures pure proxy/cache overhead & peak RPS).
	fmt.Printf("\n### Scenario 2: Zero-latency in-memory upstream (peak HTTP throughput)\n")
	directFast, rheaFast := runPair(*duration, *concurrency, 0, payload)
	printComparison(directFast, rheaFast)
}

func runPair(duration time.Duration, concurrency int, originDelay time.Duration, payload []byte) (runResult, runResult) {
	var originHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		if originDelay > 0 {
			time.Sleep(originDelay)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	// Start rhea in front of upstream.
	tmpDir, err := os.MkdirTemp("", "rhea-loadtest-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpDir)

	cfgPath := filepath.Join(tmpDir, "rhea.toml")
	cfgTOML := fmt.Sprintf(`
[server]
listen = "127.0.0.1:0"

[admin]
enabled = false

[cache]
max_memory = "128MB"
max_body_size = "10MB"
shards = 64

[[upstreams]]
name = "bench"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/api/items/*"
  ttl = "5m"
  stale_ttl = "5m"
  max_entries = 1000
`, upstream.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		panic(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		panic(err)
	}
	srv, err := server.New(cfgPath, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		panic(err)
	}
	if err := srv.Start(); err != nil {
		panic(err)
	}
	defer srv.Shutdown()

	rheaURL := "http://" + srv.ProxyAddr() + "/api/items/42"
	directURL := upstream.URL + "/api/items/42"

	// Warm rhea cache (1 request matching the worker headers).
	warmReq, _ := http.NewRequest(http.MethodGet, rheaURL, nil)
	warmReq.Header.Set("Accept-Encoding", "gzip, deflate, br")
	resp, err := http.DefaultClient.Do(warmReq)
	if err != nil {
		panic(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Header.Get("X-Cache") != "MISS" {
		panic("expected initial warmup MISS, got " + resp.Header.Get("X-Cache"))
	}

	// Benchmark direct upstream.
	originHits.Store(0)
	directRes := benchTarget("Direct upstream", directURL, duration, concurrency, &originHits)

	// Benchmark rhea (warm cache HITs).
	originHits.Store(0)
	rheaRes := benchTarget("rhea (Cache HIT)", rheaURL, duration, concurrency, &originHits)

	return directRes, rheaRes
}

func benchTarget(name, targetURL string, duration time.Duration, concurrency int, originHits *atomic.Int64) runResult {
	tr := &http.Transport{
		MaxIdleConns:        concurrency * 2,
		MaxIdleConnsPerHost: concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	ctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()

	var (
		totalReqs atomic.Int64
		totalErrs atomic.Int64
		wg        sync.WaitGroup
	)
	workerLats := make([][]time.Duration, concurrency)

	start := time.Now()
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			lats := make([]time.Duration, 0, 4096)
			for ctx.Err() == nil {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
				req.Header.Set("Accept-Encoding", "gzip, deflate, br")
				t0 := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					if ctx.Err() != nil {
						break
					}
					totalErrs.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				lats = append(lats, time.Since(t0))
				totalReqs.Add(1)
			}
			workerLats[id] = lats
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	totalCount := 0
	for _, wl := range workerLats {
		totalCount += len(wl)
	}
	all := make([]time.Duration, 0, totalCount)
	for _, wl := range workerLats {
		all = append(all, wl...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })

	reqs := totalReqs.Load()
	return runResult{
		name:       name,
		requests:   reqs,
		errors:     totalErrs.Load(),
		originHits: originHits.Load(),
		duration:   elapsed,
		rps:        float64(reqs) / elapsed.Seconds(),
		p50:        percentile(all, 0.50),
		p95:        percentile(all, 0.95),
		p99:        percentile(all, 0.99),
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(float64(len(sorted))*p)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func printComparison(direct, cached runResult) {
	fmt.Println("| Target | Requests | RPS | p50 | p95 | p99 | Origin Hits | Errors |")
	fmt.Println("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, r := range []runResult{direct, cached} {
		fmt.Printf("| %s | %d | %.0f | %s | %s | %s | %d | %d |\n",
			r.name, r.requests, r.rps, r.p50.Round(time.Microsecond), r.p95.Round(time.Microsecond), r.p99.Round(time.Microsecond), r.originHits, r.errors)
	}
	if direct.rps > 0 {
		fmt.Printf("\nSpeedup: **%.1fx** throughput, **%.1fx** lower p99 latency, origin load reduced from %d -> %d hits.\n",
			cached.rps/direct.rps,
			float64(direct.p99)/math.Max(float64(cached.p99), 1),
			direct.originHits, cached.originHits)
	}
}
