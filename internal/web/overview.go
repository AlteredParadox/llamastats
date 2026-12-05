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
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"llamastats/internal/prom"
)

// Filesystems counted as "disk", and network devices excluded from traffic.
const (
	fsTypes     = `fstype=~"ext4|xfs|btrfs|zfs"`
	netExcluded = `device!~"lo|docker.*|veth.*|br.*|cni.*|flannel.*"`
)

var overviewQueries = map[string]string{
	"up":         `up{job="node"}`,
	"up_ts":      upTimestampQuery,
	"uname":      `node_uname_info{job="node"}`,
	"dmi":        `node_dmi_info{job="node"}`,
	"cpu_info":   `node_cpu_info{job="node"}`,
	"cpu_count":  `count by (instance) (node_cpu_seconds_total{job="node",mode="idle"})`,
	"cpu_pct":    `100 * (1 - avg by (instance) (rate(node_cpu_seconds_total{job="node",mode="idle"}[2m])))`,
	"iowait_pct": `100 * avg by (instance) (rate(node_cpu_seconds_total{job="node",mode="iowait"}[2m]))`,
	"steal_pct":  `100 * avg by (instance) (rate(node_cpu_seconds_total{job="node",mode="steal"}[2m]))`,
	"ram_total":  `node_memory_MemTotal_bytes{job="node"}`,
	"ram_pct":    `100 * (1 - node_memory_MemAvailable_bytes{job="node"} / node_memory_MemTotal_bytes{job="node"})`,
	"swap_total": `node_memory_SwapTotal_bytes{job="node"}`,
	"swap_pct":   `clamp_min(100 * (1 - node_memory_SwapFree_bytes{job="node"} / node_memory_SwapTotal_bytes{job="node"}), 0)`,
	"disk_total": `sum by (instance) (node_filesystem_size_bytes{job="node",` + fsTypes + `})`,
	"disk_pct":   `100 * (1 - sum by (instance) (node_filesystem_avail_bytes{job="node",` + fsTypes + `}) / sum by (instance) (node_filesystem_size_bytes{job="node",` + fsTypes + `}))`,
	"net_rx":     `sum by (instance) (rate(node_network_receive_bytes_total{job="node",` + netExcluded + `}[2m]))`,
	"net_tx":     `sum by (instance) (rate(node_network_transmit_bytes_total{job="node",` + netExcluded + `}[2m]))`,
	"disk_read":  `sum by (instance) (rate(node_disk_read_bytes_total{job="node"}[2m]))`,
	"disk_write": `sum by (instance) (rate(node_disk_written_bytes_total{job="node"}[2m]))`,
	"uptime":     `node_time_seconds{job="node"} - node_boot_time_seconds{job="node"}`,
}

// weeklyQueries are the 7-day averages. Each averages the 5-minute rate
// over the steps where the host had data, so a host younger than a week,
// or one that was down for part of it, is averaged over the time it was
// up rather than diluted across the full 7 days (as rate(...[7d]) would).
// They scan a week of samples, so their results are cached far longer
// than the overview (see weeklyTTL) and refreshed in the background.
var weeklyQueries = map[string]string{
	"iowait_7d_pct": weeklyAvg("iowait"),
	"steal_7d_pct":  weeklyAvg("steal"),
}

func weeklyAvg(mode string) string {
	return `avg_over_time((100 * avg by (instance) (rate(node_cpu_seconds_total{job="node",mode="` + mode + `"}[5m])))[7d:5m])`
}

const (
	// weeklyTTL is how long the 7-day averages are reused. A week's
	// average barely moves in a few minutes.
	weeklyTTL = 5 * time.Minute
	// weeklyRetry is how soon failed 7-day queries are retried: not on
	// every rebuild, which would keep a struggling Prometheus busy with
	// week-long scans.
	weeklyRetry = time.Minute
)

// weeklyCache holds the last good 7-day averages by key and instance.
// It has its own lock: the refresh runs in the background, outside cacheMu.
type weeklyCache struct {
	mu     sync.Mutex
	values map[string]map[string]float64
	next   time.Time     // when to query again
	done   chan struct{} // closed when the in-flight refresh ends; nil if none
}

// startWeekly starts a background refresh of the 7-day averages when they
// are due and none is running. The overview never waits for one: a slow
// week-long query must not hold up the live columns (or every viewer
// queued on cacheMu behind them).
func (s *Server) startWeekly() {
	s.weekly.mu.Lock()
	defer s.weekly.mu.Unlock()
	if s.weekly.done != nil || s.now().Before(s.weekly.next) {
		return
	}
	done := make(chan struct{})
	s.weekly.done = done
	go func() {
		defer close(done)
		s.refreshWeekly()
	}()
}

// refreshWeekly runs the 7-day queries. A failed query keeps that key's
// last good values (or none, so the column shows "-") and is retried after
// weeklyRetry rather than weeklyTTL.
func (s *Server) refreshWeekly() {
	raw, failed := s.prom.InstantAll(context.Background(), weeklyQueries)
	s.weekly.mu.Lock()
	defer s.weekly.mu.Unlock()
	values := make(map[string]map[string]float64, len(weeklyQueries))
	for k := range weeklyQueries {
		if failed[k] != nil {
			values[k] = s.weekly.values[k]
			continue
		}
		values[k] = byInstance(raw[k])
	}
	s.weekly.values = values
	s.weekly.next = s.now().Add(weeklyTTL)
	if len(failed) > 0 {
		s.weekly.next = s.now().Add(weeklyRetry)
	}
	s.weekly.done = nil
}

// weeklyValues returns the cached 7-day averages. The map is replaced, never
// changed in place, so the caller may read it without the lock.
func (s *Server) weeklyValues() map[string]map[string]float64 {
	s.weekly.mu.Lock()
	defer s.weekly.mu.Unlock()
	return s.weekly.values
}

// upTimestampQuery yields each target's latest scrape time. An instant
// query's own sample time is the evaluation time, the same for every
// series, so it can tell neither freshness nor which duplicate is newer.
const upTimestampQuery = `timestamp(up{job="node"})`

// scrapeTimes maps instance -> latest scrape time, from timestamp(up). When
// that query failed it falls back to the evaluation time of the up samples.
func scrapeTimes(up, upTS []prom.Sample) map[string]float64 {
	out := map[string]float64{}
	for _, r := range up {
		out[r.Metric["instance"]] = r.Time
	}
	for inst, ts := range byInstance(upTS) {
		if finite(ts) {
			out[inst] = ts
		}
	}
	return out
}

// offlineTiers is the lookback used to find when an offline node was last
// up: progressively longer windows at coarser steps, stopping at the first
// window that contains an up sample.
var offlineTiers = []struct {
	lookback time.Duration
	step     int
}{
	{time.Hour, 15},
	{24 * time.Hour, 60},
	{7 * 24 * time.Hour, 300},
	{30 * 24 * time.Hour, 900},
}

type overviewResponse struct {
	Monitors []any `json:"monitors"`
	Total    int   `json:"total"`
	Online   int   `json:"online"`
	Offline  int   `json:"offline"`
	// Stale marks the last good snapshot served while Prometheus is
	// unreachable; StaleSince is when that snapshot was taken (unix).
	Stale      bool    `json:"stale,omitempty"`
	StaleSince float64 `json:"stale_since,omitempty"`
}

// errPrometheusUnavailable means the fleet could not be listed at all.
var errPrometheusUnavailable = errors.New("prometheus unavailable: the up query failed")

type onlineMonitor struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Online     bool    `json:"online"`
	Provider   string  `json:"provider"`
	Kernel     string  `json:"kernel"`
	CPUModel   string  `json:"cpu_model"`
	VMVendor   string  `json:"vm_vendor"`
	Cores      int     `json:"cores"`
	Uptime     float64 `json:"uptime"`
	CPUPct     float64 `json:"cpu_pct"`
	IOWaitPct  float64 `json:"iowait_pct"`
	StealPct   float64 `json:"steal_pct"`
	RAMTotal   float64 `json:"ram_total"`
	RAMPct     float64 `json:"ram_pct"`
	SwapTotal  float64 `json:"swap_total"`
	SwapPct    float64 `json:"swap_pct"`
	DiskTotal  float64 `json:"disk_total"`
	DiskPct    float64 `json:"disk_pct"`
	NetRx      float64 `json:"net_rx"`
	NetTx      float64 `json:"net_tx"`
	DiskRead   float64 `json:"disk_read"`
	DiskWrite  float64 `json:"disk_write"`
	LastScrape float64 `json:"last_scrape"`
	// The 7-day averages are null when unknown: the query failed, or the
	// host has no rate yet.
	IOWait7dPct *float64 `json:"iowait_7d_pct"`
	Steal7dPct  *float64 `json:"steal_7d_pct"`
	// Conflict: another host reports the same nodename (see sharedNames).
	Conflict bool `json:"conflict,omitempty"`
}

type offlineMonitor struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Online   bool   `json:"online"`
	Provider string `json:"provider"`
	// OfflineSince is the last time the node was seen up, or null when it
	// has been down for longer than the longest lookback tier.
	OfflineSince *float64 `json:"offline_since"`
	Conflict     bool     `json:"conflict,omitempty"`
}

type unameInfo struct{ nodename, kernel string }

// numericKeys are the overview queries that yield one number per instance.
var numericKeys = []string{"cpu_count", "cpu_pct", "iowait_pct", "steal_pct", "ram_total", "ram_pct",
	"swap_total", "swap_pct", "disk_total", "disk_pct", "net_rx", "net_tx", "disk_read", "disk_write", "uptime"}

// fleet is the overview query results, indexed by instance.
type fleet struct {
	up       map[string]float64
	scrapeTS map[string]float64
	provider map[string]string
	uname    map[string]unameInfo
	dmi      map[string]string
	cpuModel map[string]string
	num      map[string]map[string]float64
	weekly   map[string]map[string]float64
}

func parseUname(samples []prom.Sample) map[string]unameInfo {
	out := map[string]unameInfo{}
	for _, r := range samples {
		m := r.Metric
		out[m["instance"]] = unameInfo{
			nodename: m["nodename"], // "" falls back to the page id
			kernel:   label(m, "release", "?"),
		}
	}
	return out
}

// labelByInstance maps instance -> the given label. With firstWins, the
// first series per instance is kept (node_cpu_info has one per core);
// otherwise the last.
func labelByInstance(samples []prom.Sample, key string, firstWins bool) map[string]string {
	out := map[string]string{}
	for _, r := range samples {
		inst := r.Metric["instance"]
		if _, seen := out[inst]; seen && firstWins {
			continue
		}
		out[inst] = r.Metric[key]
	}
	return out
}

func parseFleet(raw map[string][]prom.Sample) *fleet {
	f := &fleet{
		up:       byInstance(raw["up"]),
		scrapeTS: scrapeTimes(raw["up"], raw["up_ts"]),
		provider: map[string]string{},
		uname:    parseUname(raw["uname"]),
		dmi:      labelByInstance(raw["dmi"], "system_vendor", false),
		cpuModel: labelByInstance(raw["cpu_info"], "model_name", true),
		num:      map[string]map[string]float64{},
	}
	for _, r := range raw["up"] {
		f.provider[r.Metric["instance"]] = r.Metric["provider"]
	}
	for _, k := range numericKeys {
		f.num[k] = byInstance(raw[k])
	}
	return f
}

// lastOverTime queries a metric's last value per instance over 30 days.
func (s *Server) lastOverTime(ctx context.Context, metric string, instances []string) (map[string][]prom.Sample, error) {
	type res struct {
		samples []prom.Sample
		err     error
	}
	all := prom.Parallel(instances, func(inst string) res {
		out, err := s.prom.Query(ctx, `last_over_time(`+metric+`{job="node",instance=`+prom.Quote(inst)+`}[30d])`)
		return res{out, err}
	})
	out := make(map[string][]prom.Sample, len(all))
	var firstErr error
	for inst, r := range all {
		out[inst] = r.samples
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
	}
	return out, firstErr
}

// recoverUname fills in uname for offline instances, whose node_uname_info
// drops out of instant results, from the last value in the past 30 days.
// It reports whether every recovery query succeeded.
func (s *Server) recoverUname(ctx context.Context, up map[string]float64, uname map[string]unameInfo) error {
	var need []string
	for inst, v := range up {
		if _, ok := uname[inst]; v != 1 && !ok {
			need = append(need, inst)
		}
	}
	last, err := s.lastOverTime(ctx, "node_uname_info", need)
	for inst, res := range last {
		if len(res) > 0 {
			m := res[0].Metric
			uname[inst] = unameInfo{nodename: m["nodename"], kernel: label(m, "release", "?")}
		}
	}
	return err
}

// recoverOffline fills in uname and provider for offline nodes, which drop
// out of the instant results, from their last known values in the past
// 30 days. Failures leave the fields at their fallbacks.
func (s *Server) recoverOffline(ctx context.Context, f *fleet) {
	_ = s.recoverUname(ctx, f.up, f.uname)
	var need []string
	for inst, v := range f.up {
		if v != 1 && f.provider[inst] == "" {
			need = append(need, inst)
		}
	}
	last, _ := s.lastOverTime(ctx, "up", need)
	for inst, res := range last {
		if len(res) > 0 {
			f.provider[inst] = res[0].Metric["provider"]
		}
	}
}

func (f *fleet) online(inst, id string, conflict bool) onlineMonitor {
	v := func(k string) float64 { return orZero(f.num[k][inst]) }
	info := f.unameOf(inst)
	return onlineMonitor{
		ID: id, Online: true, Conflict: conflict, // Name is set by the caller
		Provider:    f.provider[inst],
		Kernel:      info.kernel,
		CPUModel:    f.cpuModel[inst],
		VMVendor:    f.dmi[inst],
		Cores:       int(v("cpu_count")),
		Uptime:      v("uptime"),
		CPUPct:      round(v("cpu_pct"), 1),
		IOWaitPct:   round(v("iowait_pct"), 1),
		StealPct:    round(v("steal_pct"), 1),
		RAMTotal:    v("ram_total"),
		RAMPct:      round(v("ram_pct"), 1),
		SwapTotal:   v("swap_total"),
		SwapPct:     round(v("swap_pct"), 1),
		DiskTotal:   v("disk_total"),
		DiskPct:     round(v("disk_pct"), 1),
		NetRx:       v("net_rx"),
		NetTx:       v("net_tx"),
		DiskRead:    v("disk_read"),
		DiskWrite:   v("disk_write"),
		LastScrape:  f.scrapeTS[inst],
		IOWait7dPct: f.weeklyPct("iowait_7d_pct", inst),
		Steal7dPct:  f.weeklyPct("steal_7d_pct", inst),
	}
}

// weeklyPct is one host's 7-day average, rounded, or nil when unknown.
func (f *fleet) weeklyPct(key, inst string) *float64 {
	v, ok := f.weekly[key][inst]
	if !ok || !finite(v) {
		return nil
	}
	v = round(v, 1)
	return &v
}

// unameOf returns an instance's uname info; see displayNames for the name
// shown when it has no nodename.
func (f *fleet) unameOf(inst string) unameInfo {
	if info, ok := f.uname[inst]; ok {
		return info
	}
	return unameInfo{kernel: "?"}
}

// buildOverview queries the fleet. It fails only when the up query itself
// fails: that is the list of hosts, so without it an empty fleet would be
// indistinguishable from an outage. Other failed queries just leave their
// columns at zero, as before.
func (s *Server) buildOverview(ctx context.Context) (overviewResponse, error) {
	// A due 7-day refresh runs alongside the instant queries. Its values are
	// used if it has finished by the time they have, else the cached ones.
	s.startWeekly()
	raw, failed := s.prom.InstantAll(ctx, overviewQueries)
	if failed["up"] != nil {
		return overviewResponse{}, errPrometheusUnavailable
	}
	f := parseFleet(raw)
	f.weekly = s.weeklyValues()
	s.recoverOffline(ctx, f)

	instances := make([]string, 0, len(f.up))
	var offline []string
	for inst, v := range f.up {
		instances = append(instances, inst)
		if v != 1 {
			offline = append(offline, inst)
		}
	}
	sort.Strings(instances)
	names := displayNames(f, instances, s.hostSuffix)
	shared := sharedNames(names)
	since := prom.Parallel(offline, func(inst string) *float64 { return s.offlineSince(ctx, inst) })

	resp := overviewResponse{Monitors: make([]any, 0, len(instances))}
	for _, inst := range instances {
		id, name := pageID(inst), names[inst]
		if f.up[inst] == 1 {
			resp.Online++
			mon := f.online(inst, id, shared[name])
			mon.Name = name
			resp.Monitors = append(resp.Monitors, mon)
			continue
		}
		resp.Offline++
		resp.Monitors = append(resp.Monitors, offlineMonitor{
			ID: id, Name: name, Provider: f.provider[inst], OfflineSince: since[inst], Conflict: shared[name],
		})
	}
	resp.Total = len(resp.Monitors)
	return resp, nil
}

// displayNames maps each instance to the name shown for it: its nodename
// without the host suffix, or its short name when it has reported none
// (the full instance label may carry the domain HOST_SUFFIX keeps out).
func displayNames(f *fleet, instances []string, suffix string) map[string]string {
	names := make(map[string]string, len(instances))
	for _, inst := range instances {
		names[inst] = shortName(inst, suffix)
		if info := f.uname[inst]; info.nodename != "" {
			names[inst] = trimSuffix(info.nodename, suffix)
		}
	}
	return names
}

// sharedNames reports the names shown for more than one instance. Every
// host is listed and linked by its own page id, so a shared name hides
// nothing; it is only flagged, since a host can claim any nodename.
func sharedNames(names map[string]string) map[string]bool {
	count := map[string]int{}
	for _, name := range names {
		count[name]++
	}
	shared := map[string]bool{}
	for name, n := range count {
		if n > 1 {
			shared[name] = true
		}
	}
	return shared
}

// offlineSince finds the last timestamp at which inst reported up, or nil.
func (s *Server) offlineSince(ctx context.Context, inst string) *float64 {
	now := float64(s.now().UnixNano()) / 1e9
	query := fmt.Sprintf(`up{job="node",instance=%s}`, prom.Quote(inst))
	for _, tier := range offlineTiers {
		series := s.prom.Range(ctx, query, now-tier.lookback.Seconds(), now, tier.step)
		if len(series) == 0 {
			continue
		}
		var last *float64
		for _, p := range series[0].Values {
			if p.Value == "1" {
				t := p.Time
				last = &t
			}
		}
		if last != nil {
			return last
		}
	}
	return nil
}
