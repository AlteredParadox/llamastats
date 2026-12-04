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
// "box1.example.net:9100" becomes "box1" with suffix ".example.net"; see
// pageIDs for how clashes are resolved.

// normalizeSuffix turns a configured host suffix into ".domain" form, or ""
// when none is set.
func normalizeSuffix(s string) string {
	s = strings.Trim(strings.TrimSpace(s), ".")
	if s == "" {
		return ""
	}
	return "." + s
}

// trimSuffix drops suffix from h when it is a proper suffix, compared
// case-insensitively, as DNS names are.
func trimSuffix(h, suffix string) string {
	if n := len(h) - len(suffix); suffix != "" && n > 0 && strings.EqualFold(h[n:], suffix) {
		return h[:n]
	}
	return h
}

// idCandidates lists an instance's possible page ids, shortest first: the
// host without port or suffix, then with its port, then the full label.
func idCandidates(inst, suffix string) [3]string {
	if host, port, err := net.SplitHostPort(inst); err == nil && host != "" && allDigits(port) {
		short := trimSuffix(host, suffix)
		return [3]string{short, net.JoinHostPort(short, port), inst}
	}
	short := trimSuffix(inst, suffix)
	return [3]string{short, short, inst}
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

// pageIDs maps each instance to its page id: the shortest candidate (see
// idCandidates) that is unambiguous. An id is ambiguous when another
// instance has the same id, or when it equals another instance's full
// label; ambiguous ids step to their next candidate until none remain.
// Full labels are unique, so this ends, and every id is unique and never
// another host's label. Two exporters on one host ("box1.example.net:9100"
// and ":9200") thus get "box1:9100" and "box1:9200", keeping the domain out.
func pageIDs(instances []string, suffix string) map[string]string {
	cands := make(map[string][3]string, len(instances))
	level := make(map[string]int, len(instances))
	for _, inst := range instances {
		cands[inst] = idCandidates(inst, suffix) // repeats collapse: one host per label
	}
	for {
		ids := make(map[string]string, len(cands))
		owners := map[string]int{}
		for inst, c := range cands {
			ids[inst] = c[level[inst]]
			owners[ids[inst]]++
		}
		changed := false
		for inst, id := range ids {
			_, isLabel := cands[id]
			if level[inst] < 2 && (owners[id] > 1 || (id != inst && isLabel)) {
				level[inst]++
				changed = true
			}
		}
		if !changed {
			return ids
		}
	}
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
