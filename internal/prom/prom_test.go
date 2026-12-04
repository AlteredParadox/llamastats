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

package prom

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func server(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", nil) // trailing slash is trimmed
}

func TestInstant(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" || r.URL.Query().Get("query") != "up" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[
			{"metric":{"instance":"a"},"value":[1700000000.5,"1"]},
			{"metric":{"instance":"b"},"value":[1700000000.5,"NaN"]},
			{"value":[1700000000.5,"x"]},
			{"metric":{"instance":"c"},"value":[1]}]}}`))
	})
	got := c.Instant(context.Background(), "up")
	if len(got) != 4 {
		t.Fatalf("got %d samples", len(got))
	}
	if got[0].Metric["instance"] != "a" || got[0].Time != 1700000000.5 || got[0].Value != "1" {
		t.Errorf("sample 0 = %+v", got[0])
	}
	if v, ok := got[0].Float(); !ok || v != 1 {
		t.Errorf("Float = %v %v", v, ok)
	}
	if v, ok := got[1].Float(); !ok || !math.IsNaN(v) {
		t.Errorf("NaN sample Float = %v %v", v, ok)
	}
	if got[2].Metric == nil {
		t.Error("missing metric must decode to an empty map, not nil")
	}
	if _, ok := got[2].Float(); ok {
		t.Error("unparseable value reported ok")
	}
	if got[3].Value != "" {
		t.Error("malformed value tuple must be left empty")
	}
}

func TestRange(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/query_range" || q.Get("start") != "100.25" || q.Get("end") != "200" || q.Get("step") != "15" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[
			{"metric":{"instance":"a"},"values":[[100,"1"],[115,"0"],["bad","x"]]},
			{"values":[]}]}}`))
	})
	got := c.Range(context.Background(), "up", 100.25, 200, 15)
	if len(got) != 2 || len(got[0].Values) != 2 || got[0].Values[1] != (Point{115, "0"}) {
		t.Fatalf("got %+v", got)
	}
	if got[1].Metric == nil {
		t.Error("missing metric must decode to an empty map")
	}
}

func TestFailuresYieldNil(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"http error": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusBadGateway) },
		"bad json":   func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("{")) },
		"api error":  func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"status":"error"}`)) },
	}
	for name, h := range cases {
		c := server(t, h)
		if got := c.Instant(context.Background(), "up"); got != nil {
			t.Errorf("%s: Instant = %v, want nil", name, got)
		}
		if got := c.Range(context.Background(), "up", 0, 1, 1); got != nil {
			t.Errorf("%s: Range = %v, want nil", name, got)
		}
	}
	if got := New("http://127.0.0.1:1", nil).Instant(context.Background(), "up"); got != nil {
		t.Errorf("unreachable: %v", got)
	}
	if got := New("http://bad host", nil).Instant(context.Background(), "up"); got != nil {
		t.Errorf("bad URL: %v", got)
	}
}

func TestAll(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if strings.HasSuffix(r.URL.Path, "query_range") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{"q":"` + q + `"},"values":[[1,"1"]]}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{"q":"` + q + `"},"value":[1,"1"]}]}}`))
	})
	qs := map[string]string{}
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n"} {
		qs[k] = "q_" + k
	}
	inst, failed := c.InstantAll(context.Background(), qs)
	if len(failed) != 0 {
		t.Errorf("failed = %v", failed)
	}
	rng := c.RangeAll(context.Background(), qs, 0, 1, 1)
	for k, q := range qs {
		if inst[k][0].Metric["q"] != q || rng[k][0].Metric["q"] != q {
			t.Errorf("%s: results crossed keys", k)
		}
	}
}

func TestQuote(t *testing.T) {
	if got := Quote(`a"b\c`); got != `"a\"b\\c"` {
		t.Errorf("Quote = %s", got)
	}
}

// Redirects are followed only within the configured origin.
func TestRedirects(t *testing.T) {
	var otherHits int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits++
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
	}))
	t.Cleanup(other.Close)

	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query":
			if r.URL.Query().Get("query") == "away" {
				http.Redirect(w, r, other.URL+"/api/v1/query?query=x", http.StatusFound)
				return
			}
			http.Redirect(w, r, "/prom/api/v1/query?query=x", http.StatusFound)
		case "/prom/api/v1/query":
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{"instance":"a"},"value":[1,"1"]}]}}`))
		case "/api/v1/query_range":
			http.Redirect(w, r, "/api/v1/query_range", http.StatusFound) // loops
		}
	})
	if got, err := c.Query(context.Background(), "here"); err != nil || len(got) != 1 {
		t.Errorf("same-origin redirect: %v, %v", got, err)
	}
	if _, err := c.Query(context.Background(), "away"); err == nil || !strings.Contains(err.Error(), "cross-origin") {
		t.Errorf("cross-origin redirect: err = %v", err)
	}
	if otherHits != 0 {
		t.Errorf("other origin was contacted %d times", otherHits)
	}
	if got := c.Range(context.Background(), "q", 0, 1, 1); got != nil {
		t.Errorf("redirect loop: %v", got)
	}
}

// Errors must not carry the configured URL's path/query/userinfo or a
// redirect target, since they are logged.
func TestErrorsCarryNoURL(t *testing.T) {
	const marker = "s3cretmarker"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") == "away" {
			w.Header().Set("Location", "http://other.invalid/"+marker+"?t="+marker)
		} else {
			w.Header().Set("Location", "http://[bad"+marker)
		}
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	clients := map[string]*Client{
		"redirect": New("http://u:"+marker+"@"+strings.TrimPrefix(srv.URL, "http://")+"/"+marker, nil),
		"refused":  New("http://u:"+marker+"@"+strings.TrimPrefix(closed.URL, "http://")+"/"+marker+"?t="+marker, nil),
		"badurl":   New("http://u:"+marker+"@[::1/"+marker, nil),
	}
	for name, c := range clients {
		for _, q := range []string{"away", "malformed"} {
			_, err := c.Query(context.Background(), q)
			if err == nil {
				t.Errorf("%s/%s: no error", name, q)
				continue
			}
			if strings.Contains(err.Error(), marker) {
				t.Errorf("%s/%s: error leaks URL: %v", name, q, err)
			}
		}
	}
}
