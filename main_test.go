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

package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEnvOr(t *testing.T) {
	t.Setenv("LLAMASTATS_TEST_ENV", "")
	if got := envOr("LLAMASTATS_TEST_ENV", "def"); got != "def" {
		t.Errorf("unset: %q", got)
	}
	t.Setenv("LLAMASTATS_TEST_ENV", "set")
	if got := envOr("LLAMASTATS_TEST_ENV", "def"); got != "set" {
		t.Errorf("set: %q", got)
	}
}

// The binary embeds and serves its own license (AGPL §13).
func TestServerServesEmbeddedLicense(t *testing.T) {
	srv := newHTTPServer(":0", "http://127.0.0.1:1", nil, "", slog.New(slog.DiscardHandler))
	if srv.ReadHeaderTimeout == 0 {
		t.Error("ReadHeaderTimeout unset")
	}
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/license", nil))
	if !strings.Contains(rec.Body.String(), "GNU AFFERO GENERAL PUBLIC LICENSE") {
		t.Errorf("/license did not serve the embedded AGPL text (status %d)", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/third-party-licenses", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/third-party-licenses status %d", rec.Code)
	}
}

// The startup log must not print a password embedded in PROMETHEUS_URL.
func TestRedactURL(t *testing.T) {
	cases := map[string]string{
		"http://localhost:9090":                    "http://localhost:9090",
		"https://user:s3cret@prom.example:9090/x":  "https://prom.example:9090",
		"http://prom.example/s3cret/?token=s3cret": "http://prom.example",
		"http://[::1:9090":                         "(unparseable URL)",
		"s3cret":                                   "(unparseable URL)",
	}
	for in, want := range cases {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(redactURL(in), "s3cret") {
			t.Errorf("password leaked: %q", redactURL(in))
		}
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" a.example, ,b.example:8080,")
	if strings.Join(got, "|") != "a.example|b.example:8080" {
		t.Errorf("splitList = %q", got)
	}
	if splitList("") != nil {
		t.Error("empty list should be nil (allowlist off)")
	}
}
