// llamastats — a Prometheus node-exporter dashboard.
// Copyright (C) 2026 AlteredParadox
//
// This program is free software: you can redistribute it and/or modify it
// under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.
//
// This program is distributed in the hope that it will be useful, but WITHOUT
// ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or
// FITNESS FOR A PARTICULAR PURPOSE. See the GNU Affero General Public License
// for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

// Package web serves the llamastats dashboard: the two static pages, their
// JSON APIs (shaped from Prometheus node-exporter data) and the AGPL legal
// routes.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"llamastats/internal/prom"
)

//go:embed static
var staticFS embed.FS

const (
	headerContentType = "Content-Type"
	contentTypeJSON   = "application/json"
	contentTypeHTML   = "text/html; charset=utf-8"

	// defaultCacheTTL is how long a built overview is reused. The overview
	// fans out ~20 queries across the whole fleet, and the page polls it.
	defaultCacheTTL = 15 * time.Second

	// nodeMapTTL bounds how long a nodename -> instance mapping is trusted
	// without an overview rebuild. Detail pages never rebuild the overview,
	// so without expiry a detail-only viewer would follow a relabelled host's
	// old instance forever.
	nodeMapTTL = 2 * time.Minute
)

// Deps are the server's collaborators, injected by main (and by tests).
type Deps struct {
	Prom   *prom.Client
	Logger *slog.Logger

	// Version is the stamped build version, used to pin the AGPL §13 source
	// offer at /source to the running release.
	Version string
	// License and ThirdPartyLicenses are the embedded legal texts served at
	// /license and /third-party-licenses.
	License            []byte
	ThirdPartyLicenses []byte

	// AllowedHosts, when non-empty, is the list of Host header values
	// (hostnames or IPs, without port, matched case-insensitively) the
	// server answers; any other Host gets 421. It defends against DNS
	// rebinding, where a hostile page re-points its own name at this
	// server. Empty means any Host is accepted.
	AllowedHosts []string

	// Now and CacheTTL default to time.Now and 15s; tests override them.
	Now      func() time.Time
	CacheTTL time.Duration
}

// Server holds the shared state behind the handlers.
type Server struct {
	prom       *prom.Client
	logger     *slog.Logger
	version    string
	license    []byte
	thirdParty []byte
	now        func() time.Time
	cacheTTL   time.Duration
	// allowedHosts is nil when every Host is accepted.
	allowedHosts map[string]bool

	indexHTML   []byte
	monitorHTML []byte

	// cacheMu is held for the whole check-and-rebuild, so concurrent page
	// loads with a stale cache wait for one rebuild instead of each firing
	// their own fleet-wide query fan-out. The cached reply may be a stale
	// snapshot or a 503 during an outage: caching those too keeps an
	// outage from turning every page poll into a full rebuild attempt.
	cacheMu     sync.Mutex
	cacheStatus int
	cacheBody   []byte
	cacheAt     time.Time
	// lastGood is the most recent successful overview and when it was built.
	lastGood   *overviewResponse
	lastGoodAt time.Time

	// nodeMap maps a nodename (the id in page URLs) to its Prometheus
	// instance label. Replaced on every overview build; filled lazily by
	// the detail API on a cold start.
	nodeMu  sync.RWMutex
	nodeMap map[string]nodeEntry
}

// New builds a Server from its dependencies.
func New(d Deps) *Server {
	s := &Server{
		prom:       d.Prom,
		logger:     d.Logger,
		version:    d.Version,
		license:    d.License,
		thirdParty: d.ThirdPartyLicenses,
		now:        d.Now,
		cacheTTL:   d.CacheTTL,
		nodeMap:    map[string]nodeEntry{},
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.cacheTTL == 0 {
		s.cacheTTL = defaultCacheTTL
	}
	for _, h := range d.AllowedHosts {
		if h = normalizeHost(h); h != "" {
			if s.allowedHosts == nil {
				s.allowedHosts = map[string]bool{}
			}
			s.allowedHosts[h] = true
		}
	}
	// Embedded at build time, so a read failure is a broken build.
	s.indexHTML = mustRead("static/index.html")
	s.monitorHTML = mustRead("static/monitor.html")
	return s
}

func mustRead(name string) []byte {
	b, err := staticFS.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return b
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /{$}", servePage(s.indexHTML))
	mux.Handle("GET /monitor/{node}", servePage(s.monitorHTML))
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))

	mux.Handle("GET /api/overview", noStore(s.handleOverview))
	mux.Handle("GET /api/detail/{node}/{period}/{back}", noStore(s.handleDetail))

	// AGPL §13: the license texts and the source offer, for every user.
	mux.Handle("GET /license", serveLegalText(s.license, "license text not embedded in this build"))
	mux.Handle("GET /third-party-licenses", serveLegalText(s.thirdParty, "third-party notices not embedded in this build"))
	mux.HandleFunc("GET /source", s.handleSource)

	return securityHeaders(s.checkHost(mux))
}

// normalizeHost lowercases a host and strips any port and IPv6 brackets.
func normalizeHost(h string) string {
	h = strings.TrimSpace(h)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"))
}

// checkHost rejects requests whose Host is not in the allowlist, if one is
// configured.
func (s *Server) checkHost(next http.Handler) http.Handler {
	if s.allowedHosts == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowedHosts[normalizeHost(r.Host)] {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// noStore marks API replies uncacheable: they are live monitoring data.
func noStore(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func servePage(body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(headerContentType, contentTypeHTML)
		_, _ = w.Write(body)
	})
}

func writeJSON(w http.ResponseWriter, body []byte) {
	w.Header().Set(headerContentType, contentTypeJSON)
	_, _ = w.Write(body)
}

// nodeEntry is a resolved instance and when it was resolved.
type nodeEntry struct {
	inst string
	at   time.Time
}

// lookupNode returns the instance for a nodename if it was resolved within
// nodeMapTTL.
func (s *Server) lookupNode(node string) (string, bool) {
	s.nodeMu.RLock()
	defer s.nodeMu.RUnlock()
	e, ok := s.nodeMap[node]
	if !ok || s.now().Sub(e.at) >= nodeMapTTL {
		return "", false
	}
	return e.inst, true
}

func (s *Server) rememberNode(node, inst string) {
	s.nodeMu.Lock()
	defer s.nodeMu.Unlock()
	s.nodeMap[node] = nodeEntry{inst: inst, at: s.now()}
}

func (s *Server) replaceNodeMap(m map[string]string) {
	now := s.now()
	fresh := make(map[string]nodeEntry, len(m))
	for node, inst := range m {
		fresh[node] = nodeEntry{inst: inst, at: now}
	}
	s.nodeMu.Lock()
	defer s.nodeMu.Unlock()
	s.nodeMap = fresh
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	now := s.now()
	if s.cacheBody == nil || now.Sub(s.cacheAt) >= s.cacheTTL {
		// Detached from the request: the result is shared with every other
		// viewer via the cache, so one client disconnecting must not cancel it.
		s.cacheStatus, s.cacheBody = s.overviewReply(context.WithoutCancel(r.Context()), now)
		// The TTL runs from when the rebuild finished: a rebuild slower than
		// the TTL would otherwise be cached already expired, and every
		// request queued on cacheMu would rebuild again.
		s.cacheAt = s.now()
	}
	w.Header().Set(headerContentType, contentTypeJSON)
	w.WriteHeader(s.cacheStatus)
	_, _ = w.Write(s.cacheBody)
}

// overviewReply builds the overview reply. When Prometheus is unreachable
// it serves the last good snapshot flagged stale, or 503 if there is none,
// rather than an empty fleet that would look like every host vanished.
func (s *Server) overviewReply(ctx context.Context, now time.Time) (int, []byte) {
	resp, err := s.buildOverview(ctx)
	if err == nil {
		s.lastGood, s.lastGoodAt = &resp, now
	} else {
		s.logger.Warn("overview unavailable", "err", err, "have_snapshot", s.lastGood != nil)
		if s.lastGood == nil {
			return http.StatusServiceUnavailable, []byte(`{"error":"prometheus unavailable"}`)
		}
		resp = *s.lastGood
		resp.Stale = true
		resp.StaleSince = float64(s.lastGoodAt.UnixNano()) / 1e9
	}
	body, err := json.Marshal(resp)
	if err != nil {
		s.logger.Error("encode overview", "err", err)
		return http.StatusInternalServerError, []byte(`{"error":"internal error"}`)
	}
	return http.StatusOK, body
}

// ── numeric helpers ────────────────────────────────────────────────

// finite reports whether v is neither NaN nor ±Inf. encoding/json refuses
// non-finite floats, so every value headed for a response passes through
// here or through orZero.
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// orZero maps NaN/±Inf to 0.
func orZero(v float64) float64 {
	if !finite(v) {
		return 0
	}
	return v
}

// round rounds to n decimal places the way Python's round() does: correctly
// rounded from the exact binary value, ties to even. strconv's fixed-point
// formatting has exactly those semantics, unlike math.Round(v*10^n)/10^n,
// which double-rounds.
func round(v float64, n int) float64 {
	if !finite(v) {
		return 0
	}
	r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', n, 64), 64)
	return r
}

// byInstance maps instant samples to instance -> value, skipping samples
// whose value does not parse.
func byInstance(samples []prom.Sample) map[string]float64 {
	out := make(map[string]float64, len(samples))
	for _, s := range samples {
		if v, ok := s.Float(); ok {
			out[s.Metric["instance"]] = v
		}
	}
	return out
}

// label returns a label value, or def when the label is absent.
func label(m map[string]string, key, def string) string {
	if v, ok := m[key]; ok {
		return v
	}
	return def
}

// firstFloat parses the value of the first sample, or 0 (also for NaN/Inf).
func firstFloat(samples []prom.Sample) float64 {
	if len(samples) == 0 {
		return 0
	}
	v, _ := samples[0].Float()
	return orZero(v)
}
