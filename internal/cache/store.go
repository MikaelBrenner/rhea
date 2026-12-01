package cache

import (
	"context"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StoreOptions configures a sharded bounded in-memory cache Store.
type StoreOptions struct {
	MaxMemory       int64
	Shards          int
	RouteMaxEntries map[string]int
}

// RouteStatsSnapshot is the JSON-serializable per-route stats view.
type RouteStatsSnapshot struct {
	RouteID     string `json:"route_id"`
	Entries     int64  `json:"entries"`
	MaxEntries  int    `json:"max_entries"`
	MemoryBytes int64  `json:"memory_bytes"`
	Hits        uint64 `json:"hits"`
	Misses      uint64 `json:"misses"`
	StaleHits   uint64 `json:"stale_hits"`
	Evictions   uint64 `json:"evictions"`
}

// Snapshot is the JSON-serializable global cache stats view.
type Snapshot struct {
	Entries            int64                `json:"entries"`
	MemoryBytes        int64                `json:"memory_bytes"`
	MaxMemoryBytes     int64                `json:"max_memory_bytes"`
	Hits               uint64               `json:"hits"`
	Misses             uint64               `json:"misses"`
	StaleHits          uint64               `json:"stale_hits"`
	Bypasses           uint64               `json:"bypasses"`
	Evictions          uint64               `json:"evictions"`
	Purges             uint64               `json:"purges"`
	Revalidations      uint64               `json:"revalidations"`
	RevalidationErrors uint64               `json:"revalidation_errors"`
	HitRatio           float64              `json:"hit_ratio"`
	Routes             []RouteStatsSnapshot `json:"routes"`
}

type routeCounters struct {
	entries    atomic.Int64
	memBytes   atomic.Int64
	hits       atomic.Uint64
	misses     atomic.Uint64
	staleHits  atomic.Uint64
	evictions  atomic.Uint64
	maxEntries atomic.Int64
}

type shardNode struct {
	entry     *Entry
	rc        *routeCounters
	prev      *shardNode
	next      *shardNode
	routePrev *shardNode
	routeNext *shardNode
}

// clockRing is an intrusive circular doubly-linked list supporting O(1) insert,
// O(1) delete, and Clock/Second-Chance LRU eviction.
type clockRing struct {
	hand  *shardNode
	count int
}

func (r *clockRing) pushGlobal(n *shardNode) {
	if r.hand == nil {
		n.prev = n
		n.next = n
		r.hand = n
	} else {
		// Insert right before hand so newly inserted items get the longest lifetime
		// before the clock hand wraps around to inspect them.
		tail := r.hand.prev
		tail.next = n
		n.prev = tail
		n.next = r.hand
		r.hand.prev = n
	}
	r.count++
}

func (r *clockRing) removeGlobal(n *shardNode) {
	if r.count == 0 {
		return
	}
	if r.count == 1 {
		r.hand = nil
	} else {
		n.prev.next = n.next
		n.next.prev = n.prev
		if r.hand == n {
			r.hand = n.next
		}
	}
	n.prev = nil
	n.next = nil
	r.count--
}

func (r *clockRing) pushRoute(n *shardNode) {
	if r.hand == nil {
		n.routePrev = n
		n.routeNext = n
		r.hand = n
	} else {
		tail := r.hand.routePrev
		tail.routeNext = n
		n.routePrev = tail
		n.routeNext = r.hand
		r.hand.routePrev = n
	}
	r.count++
}

func (r *clockRing) removeRoute(n *shardNode) {
	if r.count == 0 {
		return
	}
	if r.count == 1 {
		r.hand = nil
	} else {
		n.routePrev.routeNext = n.routeNext
		n.routeNext.routePrev = n.routePrev
		if r.hand == n {
			r.hand = n.routeNext
		}
	}
	n.routePrev = nil
	n.routeNext = nil
	r.count--
}

// selectVictimGlobal advances the Clock hand and returns the next eviction victim
// (skipping skipKey if other items exist).
func (r *clockRing) selectVictimGlobal(skipKey string) *shardNode {
	if r.count == 0 || r.hand == nil {
		return nil
	}
	// At most 2 full passes: pass 1 clears accessed bits, pass 2 evicts.
	maxSteps := r.count*2 + 1
	for i := 0; i < maxSteps && r.hand != nil; i++ {
		cand := r.hand
		r.hand = cand.next
		if cand.entry.Key == skipKey {
			if r.count == 1 {
				return nil
			}
			continue
		}
		if cand.entry.accessed.Swap(false) {
			continue
		}
		return cand
	}
	return nil
}

func (r *clockRing) selectVictimRoute(skipKey string) *shardNode {
	if r.count == 0 || r.hand == nil {
		return nil
	}
	maxSteps := r.count*2 + 1
	for i := 0; i < maxSteps && r.hand != nil; i++ {
		cand := r.hand
		r.hand = cand.routeNext
		if cand.entry.Key == skipKey {
			if r.count == 1 {
				return nil
			}
			continue
		}
		if cand.entry.accessed.Swap(false) {
			continue
		}
		return cand
	}
	return nil
}

type cacheShard struct {
	mu         sync.RWMutex
	items      map[string]*shardNode
	globalRing clockRing
	routeRings map[string]*clockRing
}

// Store is a sharded, lock-free-read, memory- and entry-bounded in-memory HTTP response cache.
type Store struct {
	shards    []*cacheShard
	shardMask uint64

	maxMemory atomic.Int64

	totalEntries       atomic.Int64
	totalMemoryBytes   atomic.Int64
	hits               atomic.Uint64
	misses             atomic.Uint64
	staleHits          atomic.Uint64
	bypasses           atomic.Uint64
	evictions          atomic.Uint64
	purges             atomic.Uint64
	revalidations      atomic.Uint64
	revalidationErrors atomic.Uint64

	evictCursor atomic.Uint64

	routesMu sync.RWMutex
	routes   map[string]*routeCounters
}

// NewStore creates a new sharded Store. Shards defaults to 64 and must be a power of 2.
func NewStore(opts StoreOptions) *Store {
	nShards := opts.Shards
	if nShards <= 0 || (nShards&(nShards-1)) != 0 {
		nShards = 64
	}
	maxMem := opts.MaxMemory
	if maxMem <= 0 {
		maxMem = 256 * 1024 * 1024
	}

	shards := make([]*cacheShard, nShards)
	for i := range shards {
		shards[i] = &cacheShard{
			items:      make(map[string]*shardNode),
			routeRings: make(map[string]*clockRing),
		}
	}

	s := &Store{
		shards:    shards,
		shardMask: uint64(nShards - 1),
		routes:    make(map[string]*routeCounters, len(opts.RouteMaxEntries)),
	}
	s.maxMemory.Store(maxMem)

	for routeID, maxEntries := range opts.RouteMaxEntries {
		rc := &routeCounters{}
		rc.maxEntries.Store(int64(maxEntries))
		s.routes[routeID] = rc
	}
	return s
}

func (s *Store) getOrCreateRouteCounters(routeID string) *routeCounters {
	s.routesMu.RLock()
	rc, ok := s.routes[routeID]
	s.routesMu.RUnlock()
	if ok {
		return rc
	}

	s.routesMu.Lock()
	defer s.routesMu.Unlock()
	if rc, ok = s.routes[routeID]; ok {
		return rc
	}
	rc = &routeCounters{}
	s.routes[routeID] = rc
	return rc
}

// Reconfigure updates global max_memory and per-route max_entries without discarding warm entries,
// immediately evicting if limits decreased.
func (s *Store) Reconfigure(maxMemory int64, routeMaxEntries map[string]int) {
	if maxMemory > 0 {
		s.maxMemory.Store(maxMemory)
	}

	s.routesMu.Lock()
	for id, maxE := range routeMaxEntries {
		rc, ok := s.routes[id]
		if !ok {
			rc = &routeCounters{}
			s.routes[id] = rc
		}
		rc.maxEntries.Store(int64(maxE))
	}
	s.routesMu.Unlock()

	// Enforce any tightened per-route caps.
	for id, maxE := range routeMaxEntries {
		if maxE > 0 {
			s.enforceRouteLimit(id, int64(maxE), "")
		}
	}
	// Enforce any tightened global memory cap.
	s.enforceGlobalMemoryLimit("")
}

// Get fetches a cached entry under a shared read lock (zero write-lock contention on hot keys).
// It evaluates freshness at `now` and returns the entry and its state.
func (s *Store) Get(key string, now time.Time) (*Entry, EntryState) {
	sh := s.shardFor(key)
	sh.mu.RLock()
	node, ok := sh.items[key]
	if !ok {
		sh.mu.RUnlock()
		return nil, StateMiss
	}
	entry := node.entry
	// Avoid cache-line write bouncing if already marked accessed.
	if !entry.accessed.Load() {
		entry.accessed.Store(true)
	}
	sh.mu.RUnlock()

	return entry, entry.State(now)
}

// GetBytes performs a zero-allocation lookup using a byte slice key.
// Go compiles `sh.items[string(key)]` without allocating a heap string.
func (s *Store) GetBytes(key []byte, now time.Time) (*Entry, EntryState) {
	sh := s.shards[fnv1a64Bytes(key)&s.shardMask]
	sh.mu.RLock()
	node, ok := sh.items[string(key)]
	if !ok {
		sh.mu.RUnlock()
		return nil, StateMiss
	}
	entry := node.entry
	if !entry.accessed.Load() {
		entry.accessed.Store(true)
	}
	sh.mu.RUnlock()

	return entry, entry.State(now)
}

// Set inserts or replaces an entry, enforcing both per-route max_entries and global max_memory.
// Returns false if the entry alone exceeds global max_memory and could not be stored.
func (s *Store) Set(entry *Entry) bool {
	if entry.SizeBytes <= 0 {
		entry.SizeBytes = entry.ComputeSize()
	}
	maxMem := s.maxMemory.Load()
	if entry.SizeBytes > maxMem {
		return false
	}

	rc := s.getOrCreateRouteCounters(entry.RouteID)
	entry.rc = rc
	sh := s.shardFor(entry.Key)

	sh.mu.Lock()
	if existing, ok := sh.items[entry.Key]; ok {
		// Replace in-place: remove old node cleanly so size & route accounting stay exact.
		s.unlinkLocked(sh, existing)
	}
	node := &shardNode{entry: entry, rc: rc}
	sh.items[entry.Key] = node
	sh.globalRing.pushGlobal(node)

	rr, ok := sh.routeRings[entry.RouteID]
	if !ok {
		rr = &clockRing{}
		sh.routeRings[entry.RouteID] = rr
	}
	rr.pushRoute(node)

	s.totalEntries.Add(1)
	s.totalMemoryBytes.Add(entry.SizeBytes)
	rc.entries.Add(1)
	rc.memBytes.Add(entry.SizeBytes)
	sh.mu.Unlock()

	if maxE := rc.maxEntries.Load(); maxE > 0 && rc.entries.Load() > maxE {
		s.enforceRouteLimit(entry.RouteID, maxE, entry.Key)
	}
	if s.totalMemoryBytes.Load() > s.maxMemory.Load() {
		s.enforceGlobalMemoryLimit(entry.Key)
	}
	return true
}

// unlinkLocked removes a node from shard map, both rings, and updates global + route counters.
// Caller must hold sh.mu.Lock().
func (s *Store) unlinkLocked(sh *cacheShard, node *shardNode) {
	delete(sh.items, node.entry.Key)
	sh.globalRing.removeGlobal(node)
	if rr, ok := sh.routeRings[node.entry.RouteID]; ok {
		rr.removeRoute(node)
		if rr.count == 0 {
			delete(sh.routeRings, node.entry.RouteID)
		}
	}
	s.totalEntries.Add(-1)
	s.totalMemoryBytes.Add(-node.entry.SizeBytes)
	node.rc.entries.Add(-1)
	node.rc.memBytes.Add(-node.entry.SizeBytes)
}

func (s *Store) enforceRouteLimit(routeID string, maxEntries int64, skipKey string) {
	rc := s.getOrCreateRouteCounters(routeID)
	nShards := uint64(len(s.shards))
	start := s.evictCursor.Add(1) & s.shardMask

	// Sweep shards at most twice to avoid infinite loops if only skipKey remains.
	emptyPasses := 0
	for rc.entries.Load() > maxEntries && emptyPasses < 2 {
		evictedAny := false
		for i := uint64(0); i < nShards && rc.entries.Load() > maxEntries; i++ {
			sh := s.shards[(start+i)&s.shardMask]
			sh.mu.Lock()
			if rr, ok := sh.routeRings[routeID]; ok && rr.count > 0 {
				if victim := rr.selectVictimRoute(skipKey); victim != nil {
					s.unlinkLocked(sh, victim)
					s.evictions.Add(1)
					rc.evictions.Add(1)
					evictedAny = true
				}
			}
			sh.mu.Unlock()
		}
		if !evictedAny {
			emptyPasses++
		}
	}
}

func (s *Store) enforceGlobalMemoryLimit(skipKey string) {
	nShards := uint64(len(s.shards))
	start := s.evictCursor.Add(1) & s.shardMask

	emptyPasses := 0
	for s.totalMemoryBytes.Load() > s.maxMemory.Load() && emptyPasses < 2 {
		evictedAny := false
		for i := uint64(0); i < nShards && s.totalMemoryBytes.Load() > s.maxMemory.Load(); i++ {
			sh := s.shards[(start+i)&s.shardMask]
			sh.mu.Lock()
			if victim := sh.globalRing.selectVictimGlobal(skipKey); victim != nil {
				vrc := victim.rc
				s.unlinkLocked(sh, victim)
				s.evictions.Add(1)
				vrc.evictions.Add(1)
				evictedAny = true
			}
			sh.mu.Unlock()
		}
		if !evictedAny {
			emptyPasses++
		}
	}
}

// PurgeAll removes every cached entry across all shards.
func (s *Store) PurgeAll() int {
	purged := 0
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, node := range sh.items {
			s.unlinkLocked(sh, node)
			purged++
		}
		sh.mu.Unlock()
	}
	if purged > 0 {
		s.purges.Add(uint64(purged))
	}
	return purged
}

// PurgeRoute removes all entries belonging to routeID.
func (s *Store) PurgeRoute(routeID string) int {
	purged := 0
	for _, sh := range s.shards {
		sh.mu.Lock()
		rr, ok := sh.routeRings[routeID]
		if ok && rr.count > 0 {
			for rr.hand != nil {
				node := rr.hand
				s.unlinkLocked(sh, node)
				purged++
			}
		}
		sh.mu.Unlock()
	}
	if purged > 0 {
		s.purges.Add(uint64(purged))
	}
	return purged
}

// PurgePrefix removes all entries whose request Path starts with prefix
// (optionally filtered by lowercased host and/or upstream name).
func (s *Store) PurgePrefix(prefix, host, upstream string) int {
	host = lowerFast(strings.TrimSpace(host))
	upstream = strings.TrimSpace(upstream)
	purged := 0

	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, node := range sh.items {
			e := node.entry
			if !strings.HasPrefix(e.Path, prefix) {
				continue
			}
			if host != "" && e.Host != host {
				continue
			}
			if upstream != "" && e.Upstream != upstream {
				continue
			}
			s.unlinkLocked(sh, node)
			purged++
		}
		sh.mu.Unlock()
	}
	if purged > 0 {
		s.purges.Add(uint64(purged))
	}
	return purged
}

// PurgeExact removes all entries matching an exact path (and optional normalized query, host, upstream).
// If query is empty, all query/encoding variants for that exact path are removed.
func (s *Store) PurgeExact(path, query, host, upstream string) int {
	host = lowerFast(strings.TrimSpace(host))
	upstream = strings.TrimSpace(upstream)
	hasQuery := query != ""
	normQuery := ""
	if hasQuery {
		normQuery = NormalizeQuery(query, nil)
	}
	purged := 0

	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, node := range sh.items {
			e := node.entry
			if e.Path != path {
				continue
			}
			if hasQuery && e.Query != normQuery {
				continue
			}
			if host != "" && e.Host != host {
				continue
			}
			if upstream != "" && e.Upstream != upstream {
				continue
			}
			s.unlinkLocked(sh, node)
			purged++
		}
		sh.mu.Unlock()
	}
	if purged > 0 {
		s.purges.Add(uint64(purged))
	}
	return purged
}

// ReapExpired sweeps all shards and deletes entries past their hard expiration (StaleUntil).
func (s *Store) ReapExpired(now time.Time) int {
	reaped := 0
	for _, sh := range s.shards {
		sh.mu.Lock()
		for _, node := range sh.items {
			if !now.Before(node.entry.StaleUntil) {
				s.unlinkLocked(sh, node)
				reaped++
			}
		}
		sh.mu.Unlock()
	}
	return reaped
}

// StartReaper starts a background goroutine that periodically removes hard-expired entries.
func (s *Store) StartReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				s.ReapExpired(now)
			}
		}
	}()
}

// Metric recording helpers (all lock-free atomic increments).
func (s *Store) RecordHit(routeID string) {
	s.hits.Add(1)
	s.getOrCreateRouteCounters(routeID).hits.Add(1)
}

// RecordHitEntry increments hit counters without any map lookup or mutex on the cache HIT hot path.
func (s *Store) RecordHitEntry(entry *Entry) {
	s.hits.Add(1)
	if entry != nil && entry.rc != nil {
		entry.rc.hits.Add(1)
	}
}

func (s *Store) RecordStaleHit(routeID string) {
	s.staleHits.Add(1)
	s.getOrCreateRouteCounters(routeID).staleHits.Add(1)
}

// RecordStaleHitEntry increments stale hit counters without any map lookup or mutex.
func (s *Store) RecordStaleHitEntry(entry *Entry) {
	s.staleHits.Add(1)
	if entry != nil && entry.rc != nil {
		entry.rc.staleHits.Add(1)
	}
}

func (s *Store) RecordMiss(routeID string) {
	s.misses.Add(1)
	s.getOrCreateRouteCounters(routeID).misses.Add(1)
}

func (s *Store) RecordBypass() {
	s.bypasses.Add(1)
}

func (s *Store) RecordRevalidation() {
	s.revalidations.Add(1)
}

func (s *Store) RecordRevalidationError() {
	s.revalidationErrors.Add(1)
}

// Stats returns a consistent point-in-time snapshot of global and per-route cache metrics.
func (s *Store) Stats() Snapshot {
	hits := s.hits.Load()
	stale := s.staleHits.Load()
	misses := s.misses.Load()
	totalServedFromCache := hits + stale
	var ratio float64
	if denom := totalServedFromCache + misses; denom > 0 {
		ratio = float64(totalServedFromCache) / float64(denom)
	}

	s.routesMu.RLock()
	routes := make([]RouteStatsSnapshot, 0, len(s.routes))
	for id, rc := range s.routes {
		routes = append(routes, RouteStatsSnapshot{
			RouteID:     id,
			Entries:     rc.entries.Load(),
			MaxEntries:  int(rc.maxEntries.Load()),
			MemoryBytes: rc.memBytes.Load(),
			Hits:        rc.hits.Load(),
			Misses:      rc.misses.Load(),
			StaleHits:   rc.staleHits.Load(),
			Evictions:   rc.evictions.Load(),
		})
	}
	s.routesMu.RUnlock()

	sort.Slice(routes, func(i, j int) bool {
		return routes[i].RouteID < routes[j].RouteID
	})

	return Snapshot{
		Entries:            s.totalEntries.Load(),
		MemoryBytes:        s.totalMemoryBytes.Load(),
		MaxMemoryBytes:     s.maxMemory.Load(),
		Hits:               hits,
		Misses:             misses,
		StaleHits:          stale,
		Bypasses:           s.bypasses.Load(),
		Evictions:          s.evictions.Load(),
		Purges:             s.purges.Load(),
		Revalidations:      s.revalidations.Load(),
		RevalidationErrors: s.revalidationErrors.Load(),
		HitRatio:           ratio,
		Routes:             routes,
	}
}

func (s *Store) shardFor(key string) *cacheShard {
	return s.shards[fnv1a64(key)&s.shardMask]
}

// fnv1a64 computes an inline, zero-allocation 64-bit FNV-1a hash.
func fnv1a64(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func fnv1a64Bytes(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for _, c := range b {
		h ^= uint64(c)
		h *= prime64
	}
	return h
}
