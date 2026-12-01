package admin

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MikaelBrenner/rhea/internal/cache"
	"github.com/MikaelBrenner/rhea/internal/version"
)

const maxPurgeBodyBytes = 64 * 1024

// ReloadResult summarizes the outcome of a validated config hot-reload.
type ReloadResult struct {
	FlushedRoutes []string `json:"flushed_routes"`
	KeptRoutes    []string `json:"kept_routes"`
	PurgedEntries int      `json:"purged_entries"`
}

// ReloadFunc triggers a validated zero-downtime config reload.
type ReloadFunc func() (ReloadResult, error)

// Handler serves rhea's internal JSON admin HTTP API (/stats, /purge, /reload).
type Handler struct {
	store       *cache.Store
	reloadFn    ReloadFunc
	startedAt   time.Time
	bearerToken atomic.Value // stores string
	log         *slog.Logger
	mux         *http.ServeMux
}

// Options configures an admin Handler.
type Options struct {
	Store       *cache.Store
	BearerToken string
	ReloadFn    ReloadFunc
	Logger      *slog.Logger
}

// NewHandler creates a configured admin API HTTP handler.
func NewHandler(opts Options) *Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		store:     opts.Store,
		reloadFn:  opts.ReloadFn,
		startedAt: time.Now(),
		log:       logger,
		mux:       http.NewServeMux(),
	}
	h.bearerToken.Store(opts.BearerToken)

	h.mux.HandleFunc("/stats", h.handleStats)
	h.mux.HandleFunc("/purge", h.handlePurge)
	h.mux.HandleFunc("/reload", h.handleReload)
	return h
}

// UpdateBearerToken atomically rotates the optional Bearer auth token on hot-reload.
func (h *Handler) UpdateBearerToken(token string) {
	h.bearerToken.Store(token)
}

// ServeHTTP authenticates requests (when bearer_token is configured) and dispatches admin routes.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorize(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="rhea-admin"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) authorize(r *http.Request) bool {
	expected, _ := h.bearerToken.Load().(string)
	if expected == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	provided := auth[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

type statsResponse struct {
	Version       string         `json:"version"`
	UptimeSeconds int64          `json:"uptime_seconds"`
	Cache         cache.Snapshot `json:"cache"`
}

func (h *Handler) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	snap := h.store.Stats()
	writeJSON(w, http.StatusOK, statsResponse{
		Version:       version.Version,
		UptimeSeconds: int64(time.Since(h.startedAt).Seconds()),
		Cache:         snap,
	})
}

type purgeRequest struct {
	All      bool   `json:"all"`
	Route    string `json:"route"`
	Prefix   string `json:"prefix"`
	Path     string `json:"path"`
	Query    string `json:"query"`
	Host     string `json:"host"`
	Upstream string `json:"upstream"`
}

type purgeResponse struct {
	Mode   string `json:"mode"`
	Purged int    `json:"purged"`
}

func (h *Handler) handlePurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req purgeRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxPurgeBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body: " + err.Error()})
		return
	}

	modes := 0
	if req.All {
		modes++
	}
	if req.Route != "" {
		modes++
	}
	if req.Prefix != "" {
		modes++
	}
	if req.Path != "" {
		modes++
	}
	if modes != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "specify exactly one of: all=true, route, prefix, or path",
		})
		return
	}

	var (
		mode   string
		purged int
	)
	switch {
	case req.All:
		mode = "all"
		purged = h.store.PurgeAll()
	case req.Route != "":
		mode = "route"
		purged = h.store.PurgeRoute(req.Route)
	case req.Prefix != "":
		mode = "prefix"
		purged = h.store.PurgePrefix(req.Prefix, req.Host, req.Upstream)
	case req.Path != "":
		mode = "exact"
		purged = h.store.PurgeExact(req.Path, req.Query, req.Host, req.Upstream)
	}

	h.log.Info("admin cache purge completed", "mode", mode, "purged", purged)
	writeJSON(w, http.StatusOK, purgeResponse{
		Mode:   mode,
		Purged: purged,
	})
}

func (h *Handler) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if h.reloadFn == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "reload is not configured"})
		return
	}
	res, err := h.reloadFn()
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrInternalReload) {
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reloaded":       true,
		"flushed_routes": res.FlushedRoutes,
		"kept_routes":    res.KeptRoutes,
		"purged_entries": res.PurgedEntries,
	})
}

// ErrInternalReload marks unexpected internal reload errors (mapped to HTTP 500).
var ErrInternalReload = errors.New("internal reload error")

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
