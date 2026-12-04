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
	"net"
	"strings"
)

// Page ids. A host's page is addressed by a short form of its Prometheus
// instance label: the scrape config sets that label and the host cannot,
// unlike its self-reported nodename, so no host can claim another's page.
// The short form drops a numeric port and the configured host suffix, so
// "box1.example.net:9100" becomes "box1" with suffix ".example.net".

// normalizeSuffix turns a configured host suffix into ".domain" form, or ""
// when none is set.
func normalizeSuffix(s string) string {
	s = strings.Trim(strings.TrimSpace(s), ".")
	if s == "" {
		return ""
	}
	return "." + s
}

// shortID drops a numeric port and, when it is a proper suffix, suffix
// (case-insensitively, as DNS names are) from an instance label.
func shortID(inst, suffix string) string {
	h := inst
	if host, port, err := net.SplitHostPort(inst); err == nil && host != "" && allDigits(port) {
		h = host
	}
	if n := len(h) - len(suffix); suffix != "" && n > 0 && strings.EqualFold(h[n:], suffix) {
		h = h[:n]
	}
	return h
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// pageIDs maps each instance to its page id. An instance keeps its full
// label whenever its short form is ambiguous: shared with another instance,
// or equal to another instance's full label. Every id is therefore unique,
// and no id names one host while being another host's label.
func pageIDs(instances []string, suffix string) map[string]string {
	labels := make(map[string]bool, len(instances))
	short := make(map[string]string, len(instances))
	count := map[string]int{}
	for _, inst := range instances {
		if labels[inst] {
			continue // several series for one target, e.g. a relabel in flight
		}
		labels[inst] = true
		short[inst] = shortID(inst, suffix)
		count[short[inst]]++
	}
	ids := make(map[string]string, len(instances))
	for _, inst := range instances {
		id := short[inst]
		if count[id] > 1 || (id != inst && labels[id]) {
			id = inst
		}
		ids[inst] = id
	}
	return ids
}

// instanceFor resolves a page id against the fleet's instances: by page id
// first, then by full label, so links from before ids were shortened keep
// working. The two cannot disagree: an id equal to another instance's label
// is never assigned. It returns "" when nothing matches.
func instanceFor(id string, instances []string, suffix string) string {
	ids := pageIDs(instances, suffix)
	for inst, pid := range ids {
		if pid == id {
			return inst
		}
	}
	if _, ok := ids[id]; ok {
		return id
	}
	return ""
}
