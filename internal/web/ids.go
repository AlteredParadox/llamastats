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
	"crypto/sha256"
	"encoding/hex"
	"net"
	"strings"
)

// Page ids. A host's page is addressed by a hash of its Prometheus instance
// label: the scrape config sets that label and the host cannot, unlike its
// self-reported nodename, so no host can claim another's page. A hash
// rather than the label keeps the scrape domain out of URLs, and unlike a
// shortened label it depends on nothing but the label itself, so a link
// keeps naming the same target however the rest of the fleet changes, and
// 404s once that target is gone.

// idLen is the length, in hex digits, of a page id (48 bits).
const idLen = 12

// idHash is the full hex hash of an instance label; a variable so tests
// can force a collision.
var idHash = func(inst string) string {
	sum := sha256.Sum256([]byte(inst))
	return hex.EncodeToString(sum[:])
}

// pageID is an instance's page id: the first idLen hex digits of its hash.
// It is a function of the label alone, never of the rest of the fleet.
func pageID(inst string) string { return idHash(inst)[:idLen] }

// isPageID reports whether id has the form of a page id. Ids of that form
// are looked up only as hashes, and anything else only as a full instance
// label (a v0.1.0 link), so the two kinds of link can never shadow each
// other.
func isPageID(id string) bool {
	if len(id) != idLen {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// instanceFor resolves a page id, or a full instance label, against the
// fleet's instances. It returns "" when nothing matches, and when two
// targets share a page id: a 48-bit collision is not worth a fallback
// scheme that would make ids depend on fleet membership, but it must not
// show one host's page under the other's link.
func instanceFor(id string, instances []string) string {
	if !isPageID(id) {
		for _, inst := range instances {
			if inst == id {
				return inst
			}
		}
		return ""
	}
	found := ""
	for _, inst := range instances {
		if pageID(inst) != id || inst == found {
			continue // repeated series for one target are one host
		}
		if found != "" {
			return ""
		}
		found = inst
	}
	return found
}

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

// shortName is the name shown for a host that reports no nodename: its
// instance label without a numeric port or the host suffix.
func shortName(inst, suffix string) string {
	if host, port, err := net.SplitHostPort(inst); err == nil && host != "" && allDigits(port) {
		inst = host
	}
	return trimSuffix(inst, suffix)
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
