package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

func main() {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":10200"
	}

	var counter atomic.Int64
	mux := http.NewServeMux()

	// Simulated slow cacheable catalog endpoint.
	mux.HandleFunc("/api/catalog/", func(w http.ResponseWriter, r *http.Request) {
		n := counter.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path":         r.URL.Path,
			"query":        r.URL.RawQuery,
			"origin_hit":   n,
			"generated_at": time.Now().UTC().Format(time.RFC3339Nano),
		})
	})

	// Excluded live endpoint (always proxied fresh).
	mux.HandleFunc("/api/catalog/live/ticker", func(w http.ResponseWriter, r *http.Request) {
		n := counter.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"live":         true,
			"origin_hit":   n,
			"generated_at": time.Now().UTC().Format(time.RFC3339Nano),
		})
	})

	// Fallback handler for uncached / mutating requests.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		n := counter.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"method":       r.Method,
			"path":         r.URL.Path,
			"origin_hit":   n,
			"generated_at": time.Now().UTC().Format(time.RFC3339Nano),
		})
	})

	slog.Info("demo-backend listening", "addr", addr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("demo-backend exited", "error", err)
		os.Exit(1)
	}
}
