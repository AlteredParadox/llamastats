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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"

	"llamastats/internal/prom"
)

// periodConfig maps a period name to its window length and query step
// (seconds). Steps are sized to return a few hundred points per window.
var periodConfig = map[string]struct{ seconds, step int }{
	"6h":  {21600, 60},
	"12h": {43200, 120},
	"24h": {86400, 240},
	"3d":  {259200, 720},
	"7d":  {604800, 1680},
	"14d": {1209600, 3360},
	"28d": {2419200, 6720},
	"3m":  {7776000, 21600},
	"6m":  {15552000, 43200},
	"1y":  {31536000, 86400},
}

// metricOrder is the column order of every row in the detail data and
// stats arrays; the page indexes into rows by position.
var metricOrder = []string{"cpu", "iowait", "steal", "ram", "swap", "disk", "net_rx", "net_tx", "disk_read", "disk_write"}

// errNodeNotFound means no target carries the requested nodename.
var errNodeNotFound = errors.New("node not found")

var (
	// nodeIDRe admits nodenames and, for hosts without node_uname_info,
	// the instance label the overview falls back to ("10.0.0.1:9100",
	// "[2001:db8::1]:9100"). Values are quoted before reaching PromQL.
	nodeIDRe = regexp.MustCompile(`^[a-zA-Z0-9._:\[\]-]+$`)
	backRe   = regexp.MustCompile(`^[0-9]+$`)
)

// maxLookback bounds how far back a detail view may page (back * period),
// well past any realistic Prometheus retention.
const maxLookback = 20 * 365 * 24 * 3600 // seconds

type detailStats struct {
	Avg     []float64 `json:"avg"`
	Max     []float64 `json:"max"`
	Current []float64 `json:"current"`
}

type disk struct {
	Device     string  `json:"device"`
	Mountpoint string  `json:"mountpoint"`
	FSType     string  `json:"fstype"`
	Size       float64 `json:"size"`
	Avail      float64 `json:"avail"`
	UsedPct    float64 `json:"used_pct"`
}

type detailResponse struct {
	// Info is a map, not a struct, because its key set is conditional:
	// nodename/kernel only when uname is present, provider only when up is.
	Info        map[string]any        `json:"info"`
	Stats       detailStats           `json:"stats"`
	Data        map[string][]*float64 `json:"data"`
	MetricOrder []string              `json:"metric_order"`
	Period      string                `json:"period"`
	Back        int                   `json:"back"`
}

func (s *Server) handleDetail(w http.ResponseWriter, r *http.Request) {
	node, period, backStr := r.PathValue("node"), r.PathValue("period"), r.PathValue("back")
	back, err := strconv.Atoi(backStr)
	if !backRe.MatchString(backStr) || err != nil {
		http.NotFound(w, r)
		return
	}
	cfg, ok := periodConfig[period]
	if !ok || !nodeIDRe.MatchString(node) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if back > maxLookback/cfg.seconds {
		http.NotFound(w, r)
		return
	}
	resp, err := s.buildDetail(r.Context(), node, period, back)
	switch {
	case errors.Is(err, errNodeNotFound):
		http.NotFound(w, r)
		return
	case err != nil:
		http.Error(w, "prometheus unavailable", http.StatusServiceUnavailable)
		return
	}
	body, err := json.Marshal(resp)
	if err != nil {
		s.logger.Error("encode detail", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, body)
}

// matchNodename returns the instances (passing keep) whose nodename is node.
func matchNodename(uname map[string]unameInfo, node string, keep func(inst string) bool) map[string]unameInfo {
	out := map[string]unameInfo{}
	for inst, info := range uname {
		if info.nodename == node && keep(inst) {
			out[inst] = info
		}
	}
	return out
}

// instanceID handles a host without node_uname_info, which the overview
// lists under its instance label: if node is such an instance (live, when
// liveOnly), it is its own candidate.
func instanceID(up map[string]float64, uname map[string]unameInfo, node string, liveOnly bool) map[string]unameInfo {
	v, listed := up[node]
	_, hasUname := uname[node]
	if !listed || hasUname || (liveOnly && v != 1) {
		return nil
	}
	return map[string]unameInfo{node: {nodename: node, kernel: "?"}}
}

// resolveInstance maps a nodename to its instance label, falling back to
// uname + up lookups when the overview has not been built yet (cold start).
// A host can carry several instance labels during a relabel, so the cold
// path applies the same preference as the overview: online, then the most
// recent scrape. If any lookup fails the live target can't be determined,
// so nothing is cached and the error is retryable.
func (s *Server) resolveInstance(ctx context.Context, node string) (string, error) {
	if inst, ok := s.lookupNode(node); ok {
		return inst, nil
	}
	raw, failed := s.prom.InstantAll(ctx, map[string]string{
		"uname": `node_uname_info{job="node"}`,
		"up":    `up{job="node"}`,
		"up_ts": upTimestampQuery,
	})
	if len(failed) > 0 {
		return "", errPrometheusUnavailable
	}
	allUp := byInstance(raw["up"])
	allUname := parseUname(raw["uname"])
	// A live match always outranks an offline one, so settle that first:
	// a healthy node's lookup must not depend on recovering the history of
	// unrelated offline targets.
	uname := matchNodename(allUname, node, func(inst string) bool { return allUp[inst] == 1 })
	if len(uname) == 0 {
		uname = instanceID(allUp, allUname, node, true)
	}
	if len(uname) == 0 {
		// Offline nodes drop out of the instant uname results; recover their
		// last known nodename the way the overview does, so an open detail
		// page keeps working through a node outage after its mapping expires.
		if err := s.recoverUname(ctx, allUp, allUname); err != nil {
			return "", errPrometheusUnavailable
		}
		uname = matchNodename(allUname, node, func(string) bool { return true })
	}
	if len(uname) == 0 {
		uname = instanceID(allUp, allUname, node, false)
	}
	if len(uname) == 0 {
		return "", errNodeNotFound
	}
	up := map[string]float64{}
	for inst := range uname {
		up[inst] = allUp[inst] // absent from up: counts as offline
	}
	inst := dedupeByNodename(up, scrapeTimes(raw["up"], raw["up_ts"]), uname)[0]
	s.rememberNode(node, inst)
	return inst, nil
}

func (s *Server) buildDetail(ctx context.Context, node, period string, back int) (*detailResponse, error) {
	inst, err := s.resolveInstance(ctx, node)
	if err != nil {
		return nil, err
	}
	cfg := periodConfig[period]
	step, duration := cfg.step, float64(cfg.seconds)
	ri := fmt.Sprintf("%ds", max(step*2, 120))

	now := float64(s.now().UnixNano()) / 1e9
	end := now - float64(back)*duration
	start := end - duration

	sel := func(extra string) string {
		sel := `job="node",instance=` + prom.Quote(inst)
		if extra != "" {
			sel += "," + extra
		}
		return "{" + sel + "}"
	}
	rangeQueries := map[string]string{
		"cpu":        `100 * (1 - avg(rate(node_cpu_seconds_total` + sel(`mode="idle"`) + `[` + ri + `])))`,
		"iowait":     `100 * avg(rate(node_cpu_seconds_total` + sel(`mode="iowait"`) + `[` + ri + `]))`,
		"steal":      `100 * avg(rate(node_cpu_seconds_total` + sel(`mode="steal"`) + `[` + ri + `]))`,
		"ram":        `100 * (1 - node_memory_MemAvailable_bytes` + sel("") + ` / node_memory_MemTotal_bytes` + sel("") + `)`,
		"swap":       `clamp_min(100 * (1 - node_memory_SwapFree_bytes` + sel("") + ` / node_memory_SwapTotal_bytes` + sel("") + `), 0)`,
		"disk":       `100 * (1 - sum(node_filesystem_avail_bytes` + sel(fsTypes) + `) / sum(node_filesystem_size_bytes` + sel(fsTypes) + `))`,
		"net_rx":     `sum(rate(node_network_receive_bytes_total` + sel(netExcluded) + `[` + ri + `]))`,
		"net_tx":     `sum(rate(node_network_transmit_bytes_total` + sel(netExcluded) + `[` + ri + `]))`,
		"disk_read":  `sum(rate(node_disk_read_bytes_total` + sel("") + `[` + ri + `]))`,
		"disk_write": `sum(rate(node_disk_written_bytes_total` + sel("") + `[` + ri + `]))`,
	}
	infoQueries := map[string]string{
		"uname":      `node_uname_info` + sel(""),
		"uptime":     `node_time_seconds` + sel("") + ` - node_boot_time_seconds` + sel(""),
		"ram_total":  `node_memory_MemTotal_bytes` + sel(""),
		"swap_total": `node_memory_SwapTotal_bytes` + sel(""),
		"disk_total": `sum(node_filesystem_size_bytes` + sel(fsTypes) + `)`,
		"disk_size":  `node_filesystem_size_bytes` + sel(fsTypes),
		"disk_avail": `node_filesystem_avail_bytes` + sel(fsTypes),
		"cores":      `count(node_cpu_seconds_total` + sel(`mode="idle"`) + `)`,
		"cpu_info":   `node_cpu_info` + sel(`cpu="0"`),
		"up":         `up` + sel(""),
	}

	// Range and info queries are independent; run both sets at once.
	var ranges map[string][]prom.Series
	done := make(chan struct{})
	go func() {
		defer close(done)
		ranges = s.prom.RangeAll(ctx, rangeQueries, start, end, step)
	}()
	info, failed := s.prom.InstantAll(ctx, infoQueries)
	<-done
	// up is the liveness answer the page shows. If it failed, Prometheus
	// is unreachable: say so (503) rather than render the node offline with
	// empty charts. A successful up=0 is a real offline node and stays 200.
	if failed["up"] != nil {
		return nil, errPrometheusUnavailable
	}

	data, stats := shapeSeries(ranges)
	return &detailResponse{
		Info:        shapeInfo(node, info),
		Stats:       stats,
		Data:        data,
		MetricOrder: metricOrder,
		Period:      period,
		Back:        back,
	}, nil
}

// shapeSeries joins the per-metric range results into one row per
// timestamp (null where a metric has no finite value) and computes
// avg/max/current per metric.
func shapeSeries(ranges map[string][]prom.Series) (map[string][]*float64, detailStats) {
	perMetric := make([]map[int64]*float64, len(metricOrder))
	stamps := map[int64]struct{}{}
	for i, key := range metricOrder {
		perMetric[i] = parsePoints(ranges[key], stamps)
	}
	sorted := make([]int64, 0, len(stamps))
	for t := range stamps {
		sorted = append(sorted, t)
	}
	sort.Slice(sorted, func(a, b int) bool { return sorted[a] < sorted[b] })

	data := make(map[string][]*float64, len(sorted))
	columns := make([][]float64, len(metricOrder)) // finite values, time order
	for _, t := range sorted {
		row := make([]*float64, len(metricOrder))
		for i := range metricOrder {
			row[i] = perMetric[i][t]
			if row[i] != nil {
				columns[i] = append(columns[i], *row[i])
			}
		}
		data[strconv.FormatInt(t, 10)] = row
	}

	stats := detailStats{
		Avg:     make([]float64, len(metricOrder)),
		Max:     make([]float64, len(metricOrder)),
		Current: make([]float64, len(metricOrder)),
	}
	for i, col := range columns {
		stats.Avg[i], stats.Max[i], stats.Current[i] = summarize(col)
	}
	return data, stats
}

// parsePoints reads the first series of a range result into timestamp ->
// value (nil where the value is missing or non-finite), recording every
// timestamp seen in stamps.
func parsePoints(series []prom.Series, stamps map[int64]struct{}) map[int64]*float64 {
	out := map[int64]*float64{}
	if len(series) == 0 {
		return out
	}
	for _, p := range series[0].Values {
		t := int64(p.Time) // truncate, as the page keys rows by whole seconds
		stamps[t] = struct{}{}
		out[t] = nil
		if v, err := strconv.ParseFloat(p.Value, 64); err == nil && finite(v) {
			out[t] = &v
		}
	}
	return out
}

// summarize returns avg, max and latest of values in time order (all 0
// when empty), each rounded to 2 places.
func summarize(values []float64) (avg, hi, current float64) {
	if len(values) == 0 {
		return 0, 0, 0
	}
	sum, hi := 0.0, values[0]
	for _, v := range values {
		sum += v
		hi = max(hi, v)
	}
	return round(sum/float64(len(values)), 2), round(hi, 2), round(values[len(values)-1], 2)
}

// shapeInfo builds the node summary shown above the charts.
func shapeInfo(node string, q map[string][]prom.Sample) map[string]any {
	info := map[string]any{}
	if u := q["uname"]; len(u) > 0 {
		info["nodename"] = label(u[0].Metric, "nodename", node)
		info["kernel"] = label(u[0].Metric, "release", "?")
	}
	info["uptime"] = firstFloat(q["uptime"])
	info["ram_total"] = firstFloat(q["ram_total"])
	info["swap_total"] = firstFloat(q["swap_total"])
	info["disk_total"] = firstFloat(q["disk_total"])

	avail := map[string]float64{}
	for _, r := range q["disk_avail"] {
		v, _ := r.Float()
		avail[r.Metric["mountpoint"]] = orZero(v)
	}
	disks := make([]disk, 0, len(q["disk_size"]))
	for _, r := range q["disk_size"] {
		m := r.Metric
		size, _ := r.Float()
		size = orZero(size)
		mount := m["mountpoint"]
		a, ok := avail[mount]
		if !ok {
			a = size
		}
		var used float64
		if size > 0 {
			used = round(100*(1-a/size), 1)
		}
		disks = append(disks, disk{
			Device: label(m, "device", "?"), Mountpoint: mount, FSType: label(m, "fstype", "?"),
			Size: size, Avail: a, UsedPct: used,
		})
	}
	sort.SliceStable(disks, func(a, b int) bool { return disks[a].Mountpoint < disks[b].Mountpoint })
	info["disks"] = disks

	info["cores"] = int(firstFloat(q["cores"]))
	cpuModel := ""
	if c := q["cpu_info"]; len(c) > 0 {
		cpuModel = c[0].Metric["model_name"]
	}
	info["cpu_model"] = cpuModel

	up := q["up"]
	info["online"] = len(up) > 0 && up[0].Value == "1"
	if len(up) > 0 {
		info["provider"] = up[0].Metric["provider"]
	}
	return info
}
