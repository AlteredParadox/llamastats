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

package web

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"llamastats/internal/prom"
)

// fakeTime is the evaluation timestamp every synthetic sample carries.
const fakeTime = 1796300000.5

// fakeProm is a synthetic Prometheus fleet:
//   - alpha: online, NaN swap, three filesystems, two cpu_info series
//   - bravo: offline, missing from instant uname and provider labels, both
//     recovered via last_over_time; last seen up at fakeTime-85
//   - charlie: offline and never seen up within any lookback tier
//   - delta: present under a stale offline IP label and an online FQDN
//     label; dedup must keep the FQDN
type fakeProm struct {
	srv      *httptest.Server
	requests atomic.Int64
	fail     atomic.Bool // answer every query with HTTP 500
	failMu   sync.Mutex
	failOnly map[string]bool // answer these exact queries with HTTP 500
	onQuery  func()          // if set, called before answering each query
	mu       sync.Mutex
	queries  []string
}

func newFakeProm(t *testing.T) *fakeProm {
	f := &fakeProm{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeProm) client() *prom.Client { return prom.New(f.srv.URL, nil) }

// failQuery makes one exact query fail (or succeed again).
func (f *fakeProm) failQuery(q string, fail bool) {
	f.failMu.Lock()
	defer f.failMu.Unlock()
	if f.failOnly == nil {
		f.failOnly = map[string]bool{}
	}
	f.failOnly[q] = fail
}

type m = map[string]string

func lbl(inst string, kv ...string) m {
	out := m{"instance": inst, "job": "node"}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

type sample struct {
	metric m
	value  string
}

func vector(samples ...sample) any {
	res := make([]any, 0, len(samples))
	for _, s := range samples {
		res = append(res, map[string]any{"metric": s.metric, "value": []any{fakeTime, s.value}})
	}
	return map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": res}}
}

func matrix(metric m, points ...[2]any) any {
	res := []any{}
	if metric != nil {
		vals := make([]any, 0, len(points))
		for _, p := range points {
			vals = append(vals, []any{p[0], p[1]})
		}
		res = append(res, map[string]any{"metric": metric, "values": vals})
	}
	return map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": res}}
}

func (f *fakeProm) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	q := r.URL.Query().Get("query")
	f.failMu.Lock()
	failQ, hook := f.failOnly[q], f.onQuery
	f.failMu.Unlock()
	if hook != nil {
		hook()
	}
	if f.fail.Load() || failQ {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(f.answer(r.URL.Path, q))
}

func (f *fakeProm) answer(path, q string) any {
	has := func(s string) bool { return strings.Contains(q, s) }
	pre := func(s string) bool { return strings.HasPrefix(q, s) }

	if strings.HasSuffix(path, "query_range") {
		switch {
		case pre("up{") && has(`"bravo:9100"`):
			return matrix(lbl("bravo:9100"), [2]any{fakeTime - 100, "1"}, [2]any{fakeTime - 85, "1"}, [2]any{fakeTime - 70, "0"})
		case pre("up{"):
			return matrix(nil)
		}
		return matrix(m{}, [2]any{fakeTime - 30.7, "1.5"}, [2]any{fakeTime, "NaN"}, [2]any{fakeTime + 30, "2.25"}, [2]any{fakeTime + 60, "+Inf"})
	}

	switch {
	case pre("last_over_time(node_uname_info") && has("bravo"):
		return vector(sample{lbl("bravo:9100", "nodename", "bravo", "release", "6.1"), "1"})
	case pre("last_over_time(up") && has("bravo"):
		return vector(sample{lbl("bravo:9100", "provider", "hetzner"), "0"})
	case pre("last_over_time"):
		return vector()
	case q == `timestamp(up{job="node"})`:
		return vector(
			sample{lbl("alpha:9100"), "1796299990"},
			sample{lbl("delta.example:9100"), "1796299995"},
			sample{lbl("10.0.0.4:9100"), "1796200000"},
		)
	case q == `up{job="node"}`:
		return vector(
			sample{lbl("alpha:9100", "provider", "ovh"), "1"},
			sample{lbl("bravo:9100"), "0"},
			sample{lbl("charlie:9100", "provider", "x"), "0"},
			sample{lbl("10.0.0.4:9100", "provider", "old"), "0"},
			sample{lbl("delta.example:9100", "provider", "new"), "1"},
		)
	case q == `node_uname_info{job="node"}`:
		return vector(
			sample{lbl("alpha:9100", "nodename", "alpha", "release", "6.8"), "1"},
			sample{lbl("10.0.0.4:9100", "nodename", "delta", "release", "5.0"), "1"},
			sample{lbl("delta.example:9100", "nodename", "delta", "release", "6.12"), "1"},
		)
	case pre("node_cpu_info"):
		return vector(
			sample{lbl("alpha:9100", "model_name", "EPYC", "cpu", "0"), "1"},
			sample{lbl("alpha:9100", "model_name", "other", "cpu", "1"), "1"},
		)
	case pre("node_dmi_info"):
		return vector(sample{lbl("alpha:9100", "system_vendor", "QEMU"), "1"})
	case pre("clamp_min") && has("Swap"):
		return vector(sample{lbl("alpha:9100"), "NaN"}, sample{lbl("delta.example:9100"), "12.25"})
	case pre("node_filesystem_size_bytes"):
		return vector(
			sample{lbl("alpha:9100", "mountpoint", "/var", "device", "sdb", "fstype", "xfs"), "2000"},
			sample{lbl("alpha:9100", "mountpoint", "/", "device", "sda", "fstype", "ext4"), "1000"},
			sample{lbl("alpha:9100", "mountpoint", "/z", "device", "z", "fstype", "zfs"), "0"},
		)
	case pre("node_filesystem_avail_bytes"):
		return vector(sample{lbl("alpha:9100", "mountpoint", "/"), "333"})
	case pre("up{"):
		return vector(sample{lbl("alpha:9100", "provider", "ovh"), "1"})
	case pre("node_uname_info{"):
		return vector(sample{lbl("alpha:9100", "nodename", "alpha", "release", "6.8"), "1"})
	}
	return vector(sample{lbl("alpha:9100"), "33.35"}, sample{lbl("delta.example:9100"), "0.25"})
}

// clock is a settable time source for cache tests.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestServer(t *testing.T) (*Server, *fakeProm, *clock) {
	t.Helper()
	f := newFakeProm(t)
	c := &clock{t: time.Unix(1796300000, 0)}
	s := New(Deps{Prom: f.client(), Now: c.now, Version: "v1.0.0", License: []byte("AGPL"), ThirdPartyLicenses: []byte("notices")})
	return s, f, c
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get(headerContentType); ct != contentTypeJSON {
		t.Errorf("content-type = %q", ct)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// js renders a decoded JSON value compactly for comparison.
func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOverview(t *testing.T) {
	s, _, _ := newTestServer(t)
	out := decode(t, get(t, s.Handler(), "/api/overview"))

	if out["total"] != 4.0 || out["online"] != 2.0 || out["offline"] != 2.0 {
		t.Fatalf("totals = %v/%v/%v, want 4/2/2", out["total"], out["online"], out["offline"])
	}
	mons := out["monitors"].([]any)
	byID := map[string]map[string]any{}
	for _, mon := range mons {
		mm := mon.(map[string]any)
		byID[mm["id"].(string)] = mm
	}

	alpha := byID["alpha"]
	want := map[string]any{
		"online": true, "provider": "ovh", "kernel": "6.8", "cpu_model": "EPYC", "vm_vendor": "QEMU",
		"cores": 33.0, "uptime": 33.35, "cpu_pct": 33.4, "swap_pct": 0.0, "ram_total": 33.35,
		"last_scrape": 1796299990.0, // timestamp(up), not the evaluation time
	}
	for k, v := range want {
		if alpha[k] != v {
			t.Errorf("alpha.%s = %v, want %v", k, alpha[k], v)
		}
	}

	bravo := byID["bravo"]
	if bravo["online"] != false || bravo["provider"] != "hetzner" || bravo["offline_since"] != fakeTime-85 {
		t.Errorf("bravo = %v", js(bravo))
	}
	if _, ok := bravo["kernel"]; ok {
		t.Error("offline monitor must not carry online-only keys")
	}

	charlie, ok := byID["charlie:9100"]
	if !ok {
		t.Fatalf("charlie missing (falls back to instance as id): %v", js(mons))
	}
	if v, present := charlie["offline_since"]; !present || v != nil {
		t.Errorf("charlie.offline_since = %v (present %v), want null", v, present)
	}

	delta := byID["delta"]
	if delta["provider"] != "new" || delta["kernel"] != "6.12" || delta["swap_pct"] != 12.2 || delta["cpu_pct"] != 0.2 {
		t.Errorf("delta dedup kept wrong instance: %v", js(delta))
	}

	if inst, _ := s.lookupNode("delta"); inst != "delta.example:9100" {
		t.Errorf("node map delta -> %q", inst)
	}
}

func TestOverviewCache(t *testing.T) {
	s, f, c := newTestServer(t)
	h := s.Handler()
	get(t, h, "/api/overview")
	n := f.requests.Load()
	get(t, h, "/api/overview")
	if got := f.requests.Load(); got != n {
		t.Errorf("cached overview hit prometheus: %d -> %d requests", n, got)
	}
	c.add(16 * time.Second)
	get(t, h, "/api/overview")
	if f.requests.Load() == n {
		t.Error("stale cache was not rebuilt")
	}
}

// Concurrent requests against a cold cache share one rebuild.
func TestOverviewConcurrentRebuild(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	get(t, h, "/api/overview")
	perBuild := f.requests.Load()

	s2, f2, _ := newTestServer(t)
	h2 := s2.Handler()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); get(t, h2, "/api/overview") }()
	}
	wg.Wait()
	if got := f2.requests.Load(); got != perBuild {
		t.Errorf("8 concurrent loads made %d prometheus requests, want %d (one build)", got, perBuild)
	}
}

func TestDetail(t *testing.T) {
	s, f, _ := newTestServer(t)
	// Cold start: no overview yet, resolved via uname.
	out := decode(t, get(t, s.Handler(), "/api/detail/alpha/6h/1"))

	if out["period"] != "6h" || out["back"] != 1.0 {
		t.Errorf("period/back = %v/%v", out["period"], out["back"])
	}
	if js(out["metric_order"]) != js(metricOrder) {
		t.Errorf("metric_order = %v", out["metric_order"])
	}

	checkDetailSeries(t, out)
	checkDetailInfo(t, out["info"].(map[string]any))

	// The rate window is max(2*step, 120s): 6h has a 60s step -> 120s.
	f.mu.Lock()
	defer f.mu.Unlock()
	found := false
	for _, q := range f.queries {
		if strings.Contains(q, `instance="alpha:9100"`) && strings.Contains(q, "[120s]") {
			found = true
		}
	}
	if !found {
		t.Error("no range query used the alpha instance with a 120s rate window")
	}
}

func checkDetailSeries(t *testing.T, out map[string]any) {
	t.Helper()
	data := out["data"].(map[string]any)
	want := map[string]string{
		"1796299969": `[1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5,1.5]`,
		"1796300000": `[null,null,null,null,null,null,null,null,null,null]`,
		"1796300030": `[2.25,2.25,2.25,2.25,2.25,2.25,2.25,2.25,2.25,2.25]`,
		"1796300060": `[null,null,null,null,null,null,null,null,null,null]`,
	}
	if len(data) != len(want) {
		t.Errorf("data has %d rows, want %d: %v", len(data), len(want), js(data))
	}
	for ts, row := range want {
		if js(data[ts]) != row {
			t.Errorf("data[%s] = %v, want %s", ts, js(data[ts]), row)
		}
	}

	stats := out["stats"].(map[string]any)
	if a := stats["avg"].([]any)[0]; a != 1.88 {
		t.Errorf("avg = %v, want 1.88", a)
	}
	if mx := stats["max"].([]any)[0]; mx != 2.25 {
		t.Errorf("max = %v", mx)
	}
	if cur := stats["current"].([]any)[9]; cur != 2.25 {
		t.Errorf("current = %v", cur)
	}
}

func checkDetailInfo(t *testing.T, info map[string]any) {
	t.Helper()
	wantInfo := map[string]any{
		"nodename": "alpha", "kernel": "6.8", "online": true, "provider": "ovh", "cores": 33.0,
		"cpu_model": "EPYC", "uptime": 33.35, "ram_total": 33.35, "swap_total": 33.35, "disk_total": 33.35,
	}
	for k, v := range wantInfo {
		if info[k] != v {
			t.Errorf("info.%s = %v, want %v", k, info[k], v)
		}
	}
	disks := js(info["disks"])
	wantDisks := `[{"avail":333,"device":"sda","fstype":"ext4","mountpoint":"/","size":1000,"used_pct":66.7},` +
		`{"avail":2000,"device":"sdb","fstype":"xfs","mountpoint":"/var","size":2000,"used_pct":0},` +
		`{"avail":0,"device":"z","fstype":"zfs","mountpoint":"/z","size":0,"used_pct":0}]`
	if disks != wantDisks {
		t.Errorf("disks = %s\nwant    %s", disks, wantDisks)
	}
}

func TestDetailUsesOverviewNodeMap(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	get(t, h, "/api/overview")
	decode(t, get(t, h, "/api/detail/delta/7d/0"))
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.queries {
		if strings.Contains(q, "10.0.0.4") && !strings.HasPrefix(q, "last_over_time") && !strings.HasPrefix(q, "up{") {
			t.Fatalf("detail queried the stale instance: %s", q)
		}
	}
}

func TestDetailOfflineInfo(t *testing.T) {
	s, _, _ := newTestServer(t)
	s.rememberNode("ghost", "ghost:9100")
	// A known node whose every query now comes back empty (e.g. it has aged
	// out of Prometheus): conditional info keys vanish, numbers zero out.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "query_range") {
			_ = json.NewEncoder(w).Encode(matrix(nil))
			return
		}
		_ = json.NewEncoder(w).Encode(vector())
	}))
	t.Cleanup(empty.Close)
	s.prom = prom.New(empty.URL, nil)

	out := decode(t, get(t, s.Handler(), "/api/detail/ghost/24h/0"))
	info := out["info"].(map[string]any)
	if info["online"] != false {
		t.Errorf("online = %v", info["online"])
	}
	for _, k := range []string{"nodename", "kernel", "provider"} {
		if _, ok := info[k]; ok {
			t.Errorf("info.%s present without its source series", k)
		}
	}
	if js(out["data"]) != "{}" || js(info["disks"]) != "[]" {
		t.Errorf("data = %s disks = %s", js(out["data"]), js(info["disks"]))
	}
	if js(out["stats"]) != `{"avg":[0,0,0,0,0,0,0,0,0,0],"current":[0,0,0,0,0,0,0,0,0,0],"max":[0,0,0,0,0,0,0,0,0,0]}` {
		t.Errorf("stats = %s", js(out["stats"]))
	}
}

func TestDetailStatus(t *testing.T) {
	s, _, _ := newTestServer(t)
	h := s.Handler()
	cases := map[string]int{
		"/api/detail/bad%20id/6h/0":                 http.StatusBadRequest,
		"/api/detail/a%3Cb/6h/0":                    http.StatusBadRequest,
		"/api/detail/alpha/9h/0":                    http.StatusBadRequest,
		"/api/detail/alpha/6h/-1":                   http.StatusNotFound,
		"/api/detail/alpha/6h/x":                    http.StatusNotFound,
		"/api/detail/alpha/6h/99999999999999999999": http.StatusNotFound,
		"/api/detail/nosuchnode/6h/0":               http.StatusNotFound,
		"/api/detail/alpha/6h":                      http.StatusNotFound,
	}
	for path, want := range cases {
		if got := get(t, h, path).Code; got != want {
			t.Errorf("%s: status %d, want %d", path, got, want)
		}
	}
}

// With Prometheus unreachable and no earlier snapshot, the overview is a
// 503, not an empty fleet that would read as "every host vanished".
func TestPrometheusDown(t *testing.T) {
	s := New(Deps{Prom: prom.New("http://127.0.0.1:1", nil)})
	rec := get(t, s.Handler(), "/api/overview")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(headerContentType) != contentTypeJSON {
		t.Errorf("overview with prometheus down = %d %q", rec.Code, rec.Body.String())
	}
	if code := get(t, s.Handler(), "/api/detail/alpha/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("detail with prometheus down = %d, want 503", code)
	}
}

func TestPages(t *testing.T) {
	s, _, _ := newTestServer(t)
	h := s.Handler()
	for path, want := range map[string]string{
		"/":                         "<title>Infrastructure Monitor</title>",
		"/monitor/alpha":            "/static/apexcharts.min.js",
		"/static/apexcharts.min.js": "ApexCharts",
	} {
		rec := get(t, h, path)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: status %d, missing %q", path, rec.Code, want)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: missing nosniff", path)
		}
	}
	if ct := get(t, h, "/").Header().Get(headerContentType); ct != contentTypeHTML {
		t.Errorf("index content-type = %q", ct)
	}
	for _, path := range []string{"/nope", "/monitor/", "/monitor/a/b", "/static/nope.js"} {
		if code := get(t, h, path).Code; code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, code)
		}
	}
}

func TestRound(t *testing.T) {
	// Python's round(): correctly rounded from the binary value, ties to even.
	cases := []struct {
		v    float64
		n    int
		want float64
	}{
		{0.25, 1, 0.2}, {0.35, 1, 0.3}, {12.25, 1, 12.2}, {33.35, 1, 33.4}, {2.675, 2, 2.67},
		{1.875, 2, 1.88}, {-0.05, 1, -0.1}, {7, 1, 7},
	}
	for _, c := range cases {
		if got := round(c.v, c.n); got != c.want {
			t.Errorf("round(%v, %d) = %v, want %v", c.v, c.n, got, c.want)
		}
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := round(bad, 1); got != 0 {
			t.Errorf("round(%v) = %v, want 0", bad, got)
		}
	}
}

// An outage after a good build serves that snapshot flagged stale, keeps
// the node map, and recovers once Prometheus is back.
func TestOverviewOutageServesStaleSnapshot(t *testing.T) {
	s, f, c := newTestServer(t)
	h := s.Handler()
	good := decode(t, get(t, h, "/api/overview"))
	builtAt := c.now()

	f.fail.Store(true)
	c.add(time.Minute)
	stale := decode(t, get(t, h, "/api/overview"))
	if stale["stale"] != true || stale["stale_since"] != float64(builtAt.Unix()) {
		t.Errorf("stale flags = %v / %v", stale["stale"], stale["stale_since"])
	}
	if js(stale["monitors"]) != js(good["monitors"]) || stale["total"] != good["total"] {
		t.Error("stale reply does not carry the last good fleet")
	}
	if inst, ok := s.lookupNode("delta"); !ok || inst != "delta.example:9100" {
		t.Errorf("outage cleared the node map: %q %v", inst, ok)
	}

	// The stale reply is cached like a good one: no rebuild within the TTL.
	n := f.requests.Load()
	get(t, h, "/api/overview")
	if f.requests.Load() != n {
		t.Error("outage reply was not cached")
	}

	f.fail.Store(false)
	c.add(time.Minute)
	fresh := decode(t, get(t, h, "/api/overview"))
	if _, ok := fresh["stale"]; ok {
		t.Error("recovered overview still flagged stale")
	}
}

// A cold detail request for a host seen under two instance labels uses the
// live one, the same choice the overview makes.
func TestDetailColdStartPrefersLiveInstance(t *testing.T) {
	s, f, _ := newTestServer(t)
	decode(t, get(t, s.Handler(), "/api/detail/delta/6h/0"))
	if inst, _ := s.lookupNode("delta"); inst != "delta.example:9100" {
		t.Errorf("cold start resolved delta to %q", inst)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.queries {
		if strings.Contains(q, `"10.0.0.4:9100"`) {
			t.Fatalf("detail queried the stale instance: %s", q)
		}
	}
}

// Label values come from the monitored nodes, so the pages must never parse
// them as markup. Guard: no innerHTML/outerHTML assignment other than
// clearing with "", and no insertAdjacentHTML / document.write at all.
func TestPagesNeverAssignMarkup(t *testing.T) {
	assign := regexp.MustCompile(`\.(innerHTML|outerHTML)\s*\+?=\s*([^;]*);`)
	banned := regexp.MustCompile(`insertAdjacentHTML|document\.write`)
	for _, name := range []string{"static/index.html", "static/monitor.html"} {
		page := string(mustRead(name))
		for _, m := range assign.FindAllStringSubmatch(page, -1) {
			if strings.TrimSpace(m[2]) != `""` {
				t.Errorf("%s: markup assignment %q; build elements and set textContent instead", name, m[0])
			}
		}
		if loc := banned.FindString(page); loc != "" {
			t.Errorf("%s: uses %s", name, loc)
		}
	}
}

// If the liveness lookup fails on a cold start, the target can't be chosen:
// reply 503 and cache nothing, so the next request (with up back) resolves
// correctly without needing an overview build in between.
func TestDetailColdStartUpFailureIsRetryable(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	f.failQuery(`up{job="node"}`, true)
	if code := get(t, h, "/api/detail/delta/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("status with up failing = %d, want 503", code)
	}
	if inst, ok := s.lookupNode("delta"); ok {
		t.Fatalf("cached %q from an incomplete lookup", inst)
	}
	f.failQuery(`up{job="node"}`, false)
	decode(t, get(t, h, "/api/detail/delta/6h/0"))
	if inst, _ := s.lookupNode("delta"); inst != "delta.example:9100" {
		t.Errorf("after recovery delta -> %q", inst)
	}
}

// The overview lists a host without node_uname_info under its instance
// label; that id must work in the detail API, warm or cold.
func TestDetailAcceptsInstanceIDs(t *testing.T) {
	for _, path := range []string{"/api/detail/charlie:9100/6h/0", "/api/detail/charlie%3A9100/6h/0"} {
		s, _, _ := newTestServer(t) // cold
		decode(t, get(t, s.Handler(), path))
		if inst, _ := s.lookupNode("charlie:9100"); inst != "charlie:9100" {
			t.Errorf("%s cold: resolved to %q", path, inst)
		}
		s2, _, _ := newTestServer(t) // warm, via the overview's node map
		h := s2.Handler()
		get(t, h, "/api/overview")
		decode(t, get(t, h, path))
	}
}

// Between two online instances of one host, the most recent scrape wins.
func TestDedupePrefersNewestScrape(t *testing.T) {
	up := map[string]float64{"a:1": 1, "b:1": 1, "c:1": 0}
	ts := map[string]float64{"a:1": 100, "b:1": 200, "c:1": 300}
	uname := map[string]unameInfo{"a:1": {nodename: "h"}, "b:1": {nodename: "h"}, "c:1": {nodename: "h"}}
	if got := dedupeByNodename(up, ts, uname); len(got) != 1 || got[0] != "b:1" {
		t.Errorf("dedupe = %v, want [b:1]", got)
	}
}

// A detail view of a node already in the lookup cache must still report a
// Prometheus outage (503), not render the node offline with empty charts.
func TestDetailWarmOutage(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	get(t, h, "/api/overview") // primes the node map
	decode(t, get(t, h, "/api/detail/alpha/6h/0"))
	f.fail.Store(true)
	if code := get(t, h, "/api/detail/alpha/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("warm detail during outage = %d, want 503", code)
	}
}

// A cached mapping is trusted for nodeMapTTL; after that a detail request
// re-resolves on its own, so a detail-only viewer follows a relabel.
func TestNodeMapExpires(t *testing.T) {
	s, _, c := newTestServer(t)
	h := s.Handler()
	s.rememberNode("delta", "10.0.0.4:9100") // the old, pre-relabel target
	decode(t, get(t, h, "/api/detail/delta/6h/0"))
	if inst, _ := s.lookupNode("delta"); inst != "10.0.0.4:9100" {
		t.Fatalf("fresh mapping not used: %q", inst)
	}
	c.add(nodeMapTTL)
	if _, ok := s.lookupNode("delta"); ok {
		t.Fatal("mapping still trusted after nodeMapTTL")
	}
	decode(t, get(t, h, "/api/detail/delta/6h/0"))
	if inst, _ := s.lookupNode("delta"); inst != "delta.example:9100" {
		t.Errorf("after expiry delta -> %q, want the live instance", inst)
	}
}

// A rebuild slower than the cache TTL must still be reused: the TTL starts
// when the rebuild finishes, not when the request that triggered it came in.
func TestOverviewCacheTTLStartsAfterRebuild(t *testing.T) {
	s, f, c := newTestServer(t)
	h := s.Handler()
	f.failMu.Lock()
	f.onQuery = func() { c.add(time.Second) } // ~25 queries: rebuild > TTL
	f.failMu.Unlock()
	get(t, h, "/api/overview")
	f.failMu.Lock()
	f.onQuery = nil
	f.failMu.Unlock()
	n := f.requests.Load()
	get(t, h, "/api/overview")
	if f.requests.Load() != n {
		t.Error("a slow rebuild was cached already expired")
	}
}

// An offline node's uname drops out of instant queries. Once its mapping
// expires, a detail-only viewer must still resolve it (via last_over_time),
// as the overview does, rather than get a 404 mid-outage.
func TestDetailOfflineNodeAfterMappingExpiry(t *testing.T) {
	s, _, c := newTestServer(t)
	h := s.Handler()
	get(t, h, "/api/overview")
	decode(t, get(t, h, "/api/detail/bravo/6h/0"))
	c.add(3 * time.Minute)
	decode(t, get(t, h, "/api/detail/bravo/6h/0"))
	if inst, _ := s.lookupNode("bravo"); inst != "bravo:9100" {
		t.Errorf("bravo -> %q", inst)
	}

	// Cold, too; and a failed recovery query is an outage, not "not found".
	s2, _, _ := newTestServer(t)
	decode(t, get(t, s2.Handler(), "/api/detail/bravo/6h/0"))

	s3, f3, _ := newTestServer(t)
	f3.failQuery(`last_over_time(node_uname_info{job="node",instance="bravo:9100"}[30d])`, true)
	if code := get(t, s3.Handler(), "/api/detail/bravo/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("failed recovery = %d, want 503", code)
	}
}

// A live node resolves without touching offline-history recovery, so a
// failing history query for an unrelated offline target can't take a
// healthy node's detail link down; the offline node itself gets a 503.
func TestDetailLiveNodeIgnoresOfflineRecoveryFailure(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	f.failQuery(`last_over_time(node_uname_info{job="node",instance="bravo:9100"}[30d])`, true)
	decode(t, get(t, h, "/api/detail/alpha/6h/0"))
	decode(t, get(t, h, "/api/detail/delta/6h/0"))
	if inst, _ := s.lookupNode("delta"); inst != "delta.example:9100" {
		t.Errorf("delta -> %q", inst)
	}
	f.mu.Lock()
	for _, q := range f.queries {
		if strings.HasPrefix(q, "last_over_time") {
			t.Errorf("live lookups ran offline recovery: %s", q)
		}
	}
	f.mu.Unlock()
	if code := get(t, h, "/api/detail/bravo/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("offline node with failing recovery = %d, want 503", code)
	}
}
