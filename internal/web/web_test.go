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
	"strconv"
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
//   - delta: nodename reported by two instances, an offline IP label and
//     an online FQDN label: both listed, by instance, flagged as a conflict
type fakeProm struct {
	srv      *httptest.Server
	requests atomic.Int64
	fail     atomic.Bool // answer every query with HTTP 500
	failMu   sync.Mutex
	failOnly map[string]bool          // answer these exact queries with HTTP 500
	onQuery  func()                   // if set, called before answering each query
	hold     map[string]chan struct{} // answer these exact queries once closed
	extraUp  map[string]string        // extra node targets, listed by up only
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
	failQ, hook, hold := f.failOnly[q], f.onQuery, f.hold[q]
	f.failMu.Unlock()
	if hook != nil {
		hook()
	}
	if hold != nil {
		<-hold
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
	case q == weeklyAvg("iowait"):
		return vector(sample{lbl("alpha:9100"), "4.44"}, sample{lbl("delta.example:9100"), "0.5"})
	case q == weeklyAvg("steal"): // delta has no steal rate yet
		return vector(sample{lbl("alpha:9100"), "1.26"})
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
		all := append([]sample{}, fleetUp...)
		for inst, v := range f.extraUp {
			all = append(all, sample{lbl(inst), v})
		}
		return vector(all...)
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
		return f.instanceUp(q)
	case pre("node_uname_info{"):
		return vector(sample{lbl("alpha:9100", "nodename", "alpha", "release", "6.8"), "1"})
	}
	return vector(sample{lbl("alpha:9100"), "33.35"}, sample{lbl("delta.example:9100"), "0.25"})
}

// fleetUp is the fleet's up vector.
var fleetUp = []sample{
	{lbl("alpha:9100", "provider", "ovh"), "1"},
	{lbl("bravo:9100"), "0"},
	{lbl("charlie:9100", "provider", "x"), "0"},
	{lbl("10.0.0.4:9100", "provider", "old"), "0"},
	{lbl("delta.example:9100", "provider", "new"), "1"},
}

// instanceUp answers up{job="node",instance="X"} for one target.
func (f *fakeProm) instanceUp(q string) any {
	m := regexp.MustCompile(`instance=("(?:[^"\\]|\\.)*")`).FindStringSubmatch(q)
	if m == nil {
		return vector()
	}
	inst, err := strconv.Unquote(m[1])
	if err != nil {
		return vector()
	}
	for _, s := range fleetUp {
		if s.metric["instance"] == inst {
			return vector(s)
		}
	}
	if v, ok := f.extraUp[inst]; ok {
		return vector(sample{lbl(inst), v})
	}
	return vector()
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

	if out["total"] != 5.0 || out["online"] != 2.0 || out["offline"] != 3.0 {
		t.Fatalf("totals = %v/%v/%v, want 5/2/3", out["total"], out["online"], out["offline"])
	}
	byID := map[string]map[string]any{}
	for _, mon := range out["monitors"].([]any) {
		mm := mon.(map[string]any)
		byID[mm["id"].(string)] = mm
	}
	expectFields(t, "alpha", byID[idOf("alpha:9100")], map[string]any{
		"name": "alpha", "online": true, "provider": "ovh", "kernel": "6.8", "cpu_model": "EPYC", "vm_vendor": "QEMU",
		"cores": 33.0, "uptime": 33.35, "cpu_pct": 33.4, "swap_pct": 0.0, "ram_total": 33.35,
		"last_scrape": 1796299990.0, // timestamp(up), not the evaluation time
	})
	expectFields(t, "bravo", byID[idOf("bravo:9100")], map[string]any{
		"name": "bravo", "online": false, "provider": "hetzner", "offline_since": fakeTime - 85,
	})
	if _, ok := byID[idOf("bravo:9100")]["kernel"]; ok {
		t.Error("offline monitor must not carry online-only keys")
	}
	charlie, ok := byID[idOf("charlie:9100")]
	if !ok {
		t.Fatalf("charlie missing: %v", js(byID))
	}
	if charlie["name"] != "charlie" {
		t.Errorf("charlie.name = %v, want its short name (no uname to name it)", charlie["name"])
	}
	if v, present := charlie["offline_since"]; !present || v != nil {
		t.Errorf("charlie.offline_since = %v (present %v), want null", v, present)
	}

	// Rows are keyed by page id: a hash of the instance label.
	// Two instances report nodename "delta": both are listed, by their
	// own ids, and flagged; neither hides the other.
	expectFields(t, "live delta", byID[idOf("delta.example:9100")], map[string]any{
		"name": "delta", "online": true, "conflict": true, "provider": "new", "kernel": "6.12", "swap_pct": 12.2, "cpu_pct": 0.2,
	})
	expectFields(t, "offline delta", byID[idOf("10.0.0.4:9100")], map[string]any{
		"name": "delta", "online": false, "conflict": true, "provider": "old",
	})
	for _, inst := range []string{"alpha:9100", "bravo:9100", "charlie:9100"} {
		if _, ok := byID[idOf(inst)]["conflict"]; ok {
			t.Errorf("%s flagged as a conflict", inst)
		}
	}
}

// holdQuery makes one exact query wait until the returned func is called.
func (f *fakeProm) holdQuery(q string) (release func()) {
	ch := make(chan struct{})
	f.failMu.Lock()
	if f.hold == nil {
		f.hold = map[string]chan struct{}{}
	}
	f.hold[q] = ch
	f.failMu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// waitWeekly waits for an in-flight 7-day refresh, if any.
func waitWeekly(s *Server) {
	s.weekly.mu.Lock()
	done := s.weekly.done
	s.weekly.mu.Unlock()
	if done != nil {
		<-done
	}
}

// weeklyRow returns one host's 7-day averages from the overview, then lets
// any 7-day refresh that overview started finish.
func weeklyRow(t *testing.T, s *Server, inst string) (iowait, steal any) {
	t.Helper()
	monitors := decode(t, get(t, s.Handler(), "/api/overview"))["monitors"].([]any)
	waitWeekly(s)
	for _, mon := range monitors {
		if mm := mon.(map[string]any); mm["id"] == idOf(inst) {
			return mm["iowait_7d_pct"], mm["steal_7d_pct"]
		}
	}
	t.Fatalf("%s missing from overview", inst)
	return nil, nil
}

// rebuilt is weeklyRow on the next overview rebuild, which sees what a
// refresh started by the previous one fetched.
func rebuilt(t *testing.T, s *Server, c *clock, inst string) (iowait, steal any) {
	t.Helper()
	c.add(16 * time.Second)
	return weeklyRow(t, s, inst)
}

func (f *fakeProm) count(q string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, seen := range f.queries {
		if seen == q {
			n++
		}
	}
	return n
}

func TestOverviewWeekly(t *testing.T) {
	s, f, c := newTestServer(t)
	weeklyRow(t, s, "alpha:9100") // starts the first refresh
	if io, st := rebuilt(t, s, c, "alpha:9100"); io != 4.4 || st != 1.3 {
		t.Errorf("alpha 7d = %v/%v, want 4.4/1.3", io, st)
	}
	// No steal series for delta: unknown, not a misleading 0%.
	if io, st := rebuilt(t, s, c, "delta.example:9100"); io != 0.5 || st != nil {
		t.Errorf("delta 7d = %v/%v, want 0.5/null", io, st)
	}
	// Overview rebuilds reuse the 7-day values until weeklyTTL.
	if n := f.count(weeklyAvg("iowait")); n != 1 {
		t.Fatalf("7d query re-ran within its TTL: %d runs", n)
	}
	c.add(weeklyTTL)
	weeklyRow(t, s, "alpha:9100")
	if n := f.count(weeklyAvg("iowait")); n != 2 {
		t.Errorf("7d query not refreshed after its TTL: %d runs", n)
	}

	// A failed refresh keeps the last good values.
	f.failQuery(weeklyAvg("iowait"), true)
	c.add(weeklyTTL)
	weeklyRow(t, s, "alpha:9100")
	if io, _ := rebuilt(t, s, c, "alpha:9100"); io != 4.4 {
		t.Errorf("alpha iowait 7d after failed refresh = %v, want last good 4.4", io)
	}
}

// A 7-day query that fails with nothing cached shows null, and is retried
// after weeklyRetry rather than on every overview rebuild.
func TestOverviewWeeklyFailure(t *testing.T) {
	s, f, c := newTestServer(t)
	f.failQuery(weeklyAvg("steal"), true)
	weeklyRow(t, s, "alpha:9100")
	if io, st := rebuilt(t, s, c, "alpha:9100"); io != 4.4 || st != nil {
		t.Fatalf("alpha 7d = %v/%v, want 4.4/null", io, st)
	}
	f.failQuery(weeklyAvg("steal"), false)
	if _, st := rebuilt(t, s, c, "alpha:9100"); st != nil {
		t.Errorf("steal 7d retried before weeklyRetry: %v", st)
	}
	if n := f.count(weeklyAvg("iowait")); n != 1 {
		t.Errorf("7d queries re-ran before weeklyRetry: %d runs", n)
	}
	c.add(weeklyRetry)
	weeklyRow(t, s, "alpha:9100")
	if _, st := rebuilt(t, s, c, "alpha:9100"); st != 1.3 {
		t.Errorf("steal 7d after retry = %v, want 1.3", st)
	}
}

// A 7-day query that hangs holds up neither the overview nor later
// rebuilds, and only one refresh runs at a time.
func TestOverviewWeeklyDoesNotBlock(t *testing.T) {
	s, f, c := newTestServer(t)
	release := f.holdQuery(weeklyAvg("iowait"))
	defer release()
	for range 3 {
		got := make(chan [2]any, 1)
		go func() {
			rec := get(t, s.Handler(), "/api/overview")
			var out struct {
				Monitors []map[string]any `json:"monitors"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			for _, mm := range out.Monitors {
				if mm["id"] == idOf("alpha:9100") {
					got <- [2]any{mm["iowait_7d_pct"], mm["cpu_pct"]}
				}
			}
		}()
		select {
		case row := <-got:
			if row[0] != nil || row[1] != 33.4 {
				t.Errorf("alpha iowait 7d/cpu = %v/%v, want null/33.4 while the 7d query hangs", row[0], row[1])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("overview waited for the hung 7-day query")
		}
		c.add(weeklyTTL + 16*time.Second)
	}
	release()
	waitWeekly(s)
	if n := f.count(weeklyAvg("iowait")); n != 1 {
		t.Errorf("7d query started %d times while one was in flight, want 1", n)
	}
}

// expectFields checks the given fields of one decoded row.
func expectFields(t *testing.T, what string, row, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if row[k] != v {
			t.Errorf("%s.%s = %v, want %v", what, k, row[k], v)
		}
	}
}

func TestOverviewCache(t *testing.T) {
	s, f, c := newTestServer(t)
	h := s.Handler()
	get(t, h, "/api/overview")
	waitWeekly(s) // its requests must not land in the counts below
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
	waitWeekly(s) // a build's count includes its 7-day refresh
	perBuild := f.requests.Load()

	s2, f2, _ := newTestServer(t)
	h2 := s2.Handler()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); get(t, h2, "/api/overview") }()
	}
	wg.Wait()
	waitWeekly(s2)
	if got := f2.requests.Load(); got != perBuild {
		t.Errorf("8 concurrent loads made %d prometheus requests, want %d (one build)", got, perBuild)
	}
}

func TestDetail(t *testing.T) {
	s, f, _ := newTestServer(t)
	// Cold start: no overview yet; the full instance label still works.
	out := decode(t, get(t, s.Handler(), "/api/detail/alpha:9100/6h/1"))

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

func TestDetailOfflineInfo(t *testing.T) {
	s, _, _ := newTestServer(t)
	// A target that is still listed (up=0) but whose every other query
	// comes back empty: conditional info keys vanish, numbers zero out.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "query_range") {
			_ = json.NewEncoder(w).Encode(matrix(nil))
			return
		}
		if strings.HasPrefix(r.URL.Query().Get("query"), "up{") {
			_ = json.NewEncoder(w).Encode(vector(sample{lbl("ghost:9100"), "0"}))
			return
		}
		_ = json.NewEncoder(w).Encode(vector())
	}))
	t.Cleanup(empty.Close)
	s.prom = prom.New(empty.URL, nil)

	out := decode(t, get(t, s.Handler(), "/api/detail/ghost:9100/24h/0"))
	info := out["info"].(map[string]any)
	if info["online"] != false {
		t.Errorf("online = %v", info["online"])
	}
	for _, k := range []string{"nodename", "kernel"} {
		if _, ok := info[k]; ok {
			t.Errorf("info.%s present without its source series", k)
		}
	}
	if info["provider"] != "" {
		t.Errorf("provider = %v, want empty (no label)", info["provider"])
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
		"/api/detail/bad%20id/6h/0":                                  http.StatusNotFound, // any sane id is looked up
		"/api/detail/a%3Cb/6h/0":                                     http.StatusNotFound,
		"/api/detail/alpha:9100/9h/0":                                http.StatusBadRequest,
		"/api/detail/alpha:9100/6h/-1":                               http.StatusNotFound,
		"/api/detail/alpha:9100/6h/x":                                http.StatusNotFound,
		"/api/detail/alpha:9100/6h/99999999999999999999":             http.StatusNotFound,
		"/api/detail/nosuchnode/6h/0":                                http.StatusNotFound,
		"/api/detail/alpha:9100/6h":                                  http.StatusNotFound,
		"/api/detail/delta/6h/0":                                     http.StatusNotFound, // a nodename is not an id
		"/api/detail/a%00b/6h/0":                                     http.StatusBadRequest,
		"/api/detail/a%FFb/6h/0":                                     http.StatusBadRequest,
		"/api/detail/" + strings.Repeat("x", maxRouteID+1) + "/6h/0": http.StatusBadRequest,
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
	if code := get(t, s.Handler(), "/api/detail/alpha:9100/6h/0").Code; code != http.StatusServiceUnavailable {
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
	waitWeekly(s) // its requests must not land in the counts below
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

// Pages are addressed by instance label, which the scrape config sets; a
// nodename, which each host reports about itself, is not an address. Two
// instances sharing nodename "delta" each get their own data, and "delta"
// itself is unknown, at the cost of one query.
func TestDetailRoutesByInstance(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	for inst, other := range map[string]string{"delta.example:9100": "10.0.0.4", "10.0.0.4:9100": "delta.example"} {
		f.mu.Lock()
		f.queries = nil
		f.mu.Unlock()
		decode(t, get(t, h, "/api/detail/"+inst+"/6h/0"))
		f.mu.Lock()
		for _, q := range f.queries {
			if strings.Contains(q, other) {
				t.Errorf("%s: queried the other instance: %s", inst, q)
			}
		}
		f.mu.Unlock()
	}
	n := f.requests.Load()
	if code := get(t, h, "/api/detail/delta/6h/0").Code; code != http.StatusNotFound {
		t.Errorf("nodename as id = %d, want 404", code)
	}
	if got := f.requests.Load() - n; got != 1 {
		t.Errorf("unknown id cost %d queries, want 1", got)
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

// If the id lookup fails, Prometheus is unreachable: 503, and the
// next request (with Prometheus back) works; nothing is remembered.
func TestDetailCheckFailureIsRetryable(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	check := `up{job="node"}`
	f.failQuery(check, true)
	if code := get(t, h, "/api/detail/alpha:9100/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("status with the check failing = %d, want 503", code)
	}
	f.failQuery(check, false)
	decode(t, get(t, h, "/api/detail/alpha:9100/6h/0"))
}

// Ids are instance labels, which Prometheus does not constrain: escaped
// forms, and labels outside any nodename character set, all work.
func TestDetailAcceptsInstanceIDs(t *testing.T) {
	s, f, _ := newTestServer(t)
	f.extraUp = map[string]string{"prod/web01": "1", "web 02": "0"}
	h := s.Handler()
	for _, path := range []string{"/api/detail/charlie:9100/6h/0", "/api/detail/charlie%3A9100/6h/0",
		"/api/detail/prod%2Fweb01/6h/0", "/api/detail/web%2002/6h/0"} {
		decode(t, get(t, h, path))
	}
	if code := get(t, h, "/monitor/prod%2Fweb01").Code; code != http.StatusOK {
		t.Errorf("page = %d", code)
	}
}

// A detail view of a node already in the lookup cache must still report a
// Prometheus outage (503), not render the node offline with empty charts.
func TestDetailWarmOutage(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	decode(t, get(t, h, "/api/detail/alpha:9100/6h/0"))
	f.fail.Store(true)
	if code := get(t, h, "/api/detail/alpha:9100/6h/0").Code; code != http.StatusServiceUnavailable {
		t.Errorf("warm detail during outage = %d, want 503", code)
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
	waitWeekly(s) // its queries advance the clock too
	f.failMu.Lock()
	f.onQuery = nil
	f.failMu.Unlock()
	n := f.requests.Load()
	get(t, h, "/api/overview")
	if f.requests.Load() != n {
		t.Error("a slow rebuild was cached already expired")
	}
}

// An offline host's detail page needs no history lookups to be found, so
// a failing history query affects nobody's routing.
func TestDetailOfflineHostNeedsNoHistory(t *testing.T) {
	s, f, _ := newTestServer(t)
	h := s.Handler()
	f.failQuery(`last_over_time(node_uname_info{job="node",instance="bravo:9100"}[30d])`, true)
	for _, id := range []string{"bravo:9100", "alpha:9100", "delta.example:9100"} {
		decode(t, get(t, h, "/api/detail/"+id+"/6h/0"))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.queries {
		if strings.HasPrefix(q, "last_over_time") {
			t.Errorf("detail ran a history lookup: %s", q)
		}
	}
}

// idOf is an instance's page id.
func idOf(inst string) string { return pageID(inst) }

func TestPageIDs(t *testing.T) {
	insts := []string{"a:9100", "a:9100", "b.example.net:9100", "prod/web01", "[2001:db8::1]:9100"}
	for _, inst := range insts {
		id := pageID(inst)
		if id != idHash(inst)[:12] || !isPageID(id) {
			t.Errorf("id(%q) = %q", inst, id)
		}
		if r := instanceFor(id, insts); r != inst {
			t.Errorf("instanceFor(%q) = %q, want %q", id, r, inst)
		}
		if r := instanceFor(inst, insts); r != inst {
			t.Errorf("full label %q resolves to %q", inst, r)
		}
	}
	if r := instanceFor(pageID("a:9100"), []string{"b.example.net:9100"}); r != "" {
		t.Errorf("a removed target's id resolves to %q", r)
	}
	for id, want := range map[string]bool{"0123456789ab": true, "0123456789AB": false, "0123456789a": false, "0123456789abc": false, "0123456789ag": false} {
		if isPageID(id) != want {
			t.Errorf("isPageID(%q) = %v", id, !want)
		}
	}
}

// Ids never depend on fleet membership. If two targets share an id, the
// link resolves to neither, and once one of them is gone it again means
// the other: the id it always had. A label shaped like an id is reachable
// only by its own hash, never by a link that happens to spell it.
func TestPageIDCollision(t *testing.T) {
	old := idHash
	t.Cleanup(func() { idHash = old })
	idHash = func(inst string) string {
		if inst == "x" || inst == "y" {
			return "000000000000" + inst
		}
		return old(inst)
	}
	if r := instanceFor("000000000000", []string{"x", "y", "z"}); r != "" {
		t.Errorf("shared id resolves to %q", r)
	}
	if r := instanceFor("000000000000", []string{"x", "z"}); r != "x" {
		t.Errorf("after y left, id resolves to %q, want x", r)
	}
	if pageID("x") != "000000000000" {
		t.Errorf("id changed: %q", pageID("x"))
	}
	label := "abcdef012345"
	if r := instanceFor(label, []string{label}); r != "" {
		t.Errorf("hash-shaped label resolved by spelling: %q", r)
	}
	if r := instanceFor(pageID(label), []string{label}); r != label {
		t.Errorf("hash-shaped label by its id = %q", r)
	}
}

func TestShortNames(t *testing.T) {
	for in, want := range map[string]string{
		"box1.example.net:9100": "box1", "box1.EXAMPLE.NET": "box1", "example.net:9100": "example.net",
		"d.other:9100": "d.other", "x:http": "x:http", "[2001:db8::1]:9100": "2001:db8::1",
	} {
		if got := shortName(in, ".example.net"); got != want {
			t.Errorf("shortName(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"": "", " . ": "", "example.net": ".example.net", ".example.net.": ".example.net"} {
		if got := normalizeSuffix(in); got != want {
			t.Errorf("normalizeSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

// With HOST_SUFFIX set, the domain leaves the overview: names lose it and
// ids are hashes. A detail page is reachable by id and by full label.
func TestHostSuffix(t *testing.T) {
	f := newFakeProm(t)
	s := New(Deps{Prom: f.client(), HostSuffix: "example"})
	h := s.Handler()
	body := get(t, h, "/api/overview").Body.String()
	if strings.Contains(body, "example") || !strings.Contains(body, idOf("delta.example:9100")) {
		t.Errorf("overview = %s", body)
	}
	for _, id := range []string{idOf("delta.example:9100"), "delta.example:9100"} {
		f.mu.Lock()
		f.queries = nil
		f.mu.Unlock()
		decode(t, get(t, h, "/api/detail/"+id+"/6h/0"))
		f.mu.Lock()
		hit := false
		for _, q := range f.queries {
			hit = hit || strings.Contains(q, `instance="delta.example:9100"`)
		}
		f.mu.Unlock()
		if !hit {
			t.Errorf("%s did not resolve to delta.example:9100", id)
		}
	}
	for _, id := range []string{"delta", "delta.example"} {
		if code := get(t, h, "/api/detail/"+id+"/6h/0").Code; code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", id, code)
		}
	}
}

// A host reporting its FQDN as nodename is shown without the suffix too,
// in the overview and on its detail page; one reporting nothing is shown
// by its short name.
func TestHostSuffixTrimsNodenames(t *testing.T) {
	f := &fleet{uname: map[string]unameInfo{"a.example.net:9100": {nodename: "a.EXAMPLE.net"}, "b:9100": {nodename: "b"}}}
	got := displayNames(f, []string{"a.example.net:9100", "b:9100", "c.example.net:9100"}, ".example.net")
	want := map[string]string{"a.example.net:9100": "a", "b:9100": "b", "c.example.net:9100": "c"}
	if js(got) != js(want) {
		t.Errorf("displayNames = %s, want %s", js(got), js(want))
	}
	info := shapeInfo("a", ".example.net", map[string][]prom.Sample{
		"uname": {{Metric: lbl("a.example.net:9100", "nodename", "a.example.net", "release", "6.1")}},
	})
	if info["nodename"] != "a" || info["name"] != "a" {
		t.Errorf("detail nodename/name = %v/%v, want a/a", info["nodename"], info["name"])
	}
}
