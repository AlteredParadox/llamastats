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
	"net/http"
	"net/http/httptest"
	"testing"
)

// With an allowlist, only listed Host values are answered (DNS rebinding:
// a hostile page's own hostname resolving to this server must be refused).
func TestAllowedHosts(t *testing.T) {
	f := newFakeProm(t)
	s := New(Deps{Prom: f.client(), AllowedHosts: []string{"Dash.Example", " ", "[::1]", "127.0.0.1:8080"}})
	h := s.Handler()
	cases := map[string]int{
		"dash.example":            http.StatusOK,
		"DASH.example:8080":       http.StatusOK,
		"[::1]:8080":              http.StatusOK,
		"127.0.0.1":               http.StatusOK,
		"rebind.attacker.example": http.StatusMisdirectedRequest,
		"dash.example.attacker":   http.StatusMisdirectedRequest,
		"":                        http.StatusMisdirectedRequest,
	}
	for host, want := range cases {
		for _, path := range []string{"/api/overview", "/", "/license"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if path == "/license" && want == http.StatusOK {
				continue // empty license text: status is not the point here
			}
			if rec.Code != want {
				t.Errorf("Host %q %s: status %d, want %d", host, path, rec.Code, want)
			}
			if rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Errorf("Host %q %s: security headers missing", host, path)
			}
		}
	}
}

// Without an allowlist every Host is accepted, as before.
func TestNoAllowlistAcceptsAnyHost(t *testing.T) {
	s, _, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	req.Host = "anything.example"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
}

// API replies are live data and must not be cached, error replies included.
func TestAPINoStore(t *testing.T) {
	s, _, _ := newTestServer(t)
	h := s.Handler()
	for _, path := range []string{"/api/overview", "/api/detail/alpha:9100/6h/0", "/api/detail/nosuchnode/6h/0", "/api/detail/a%3Cb/6h/0"} {
		if got := get(t, h, path).Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q", path, got)
		}
	}
	if got := get(t, h, "/").Header().Get("Cache-Control"); got != "" {
		t.Errorf("page: Cache-Control %q, want none", got)
	}
}

// back pages through history; it is capped at maxLookback.
func TestDetailBackCap(t *testing.T) {
	s, _, _ := newTestServer(t)
	h := s.Handler()
	for path, want := range map[string]int{
		"/api/detail/alpha:9100/1y/20":    http.StatusOK,
		"/api/detail/alpha:9100/1y/21":    http.StatusNotFound,
		"/api/detail/alpha:9100/6h/29200": http.StatusOK,
		"/api/detail/alpha:9100/6h/29201": http.StatusNotFound,
	} {
		if got := get(t, h, path).Code; got != want {
			t.Errorf("%s: status %d, want %d", path, got, want)
		}
	}
}
