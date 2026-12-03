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
	srv := newHTTPServer(":0", "http://127.0.0.1:1", slog.New(slog.DiscardHandler))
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
