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

// Package prom is a minimal Prometheus HTTP API client: instant and range
// queries, nothing else. It is deliberately forgiving — a failed query yields
// no results (and a logged warning) rather than an error, so one bad query
// degrades a page instead of failing it.
package prom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Per-request timeouts: instant queries are cheap, range queries over a year
// of data are not.
const (
	instantTimeout = 10 * time.Second
	rangeTimeout   = 30 * time.Second
	// maxParallel bounds concurrent queries against Prometheus.
	maxParallel = 12
)

// Sample is one series of an instant-query result.
type Sample struct {
	Metric map[string]string
	Time   float64 // evaluation timestamp (unix seconds)
	Value  string  // raw sample value; Prometheus encodes it as a string
}

// Float parses the sample value. NaN and ±Inf parse successfully.
func (s Sample) Float() (float64, bool) {
	v, err := strconv.ParseFloat(s.Value, 64)
	return v, err == nil
}

// Point is one value of a range-query series.
type Point struct {
	Time  float64
	Value string
}

// Series is one series of a range-query result.
type Series struct {
	Metric map[string]string
	Values []Point
}

// Client queries one Prometheus server.
type Client struct {
	base   string
	http   *http.Client
	logger *slog.Logger
}

// New returns a client for the Prometheus server at baseURL
// (e.g. "http://localhost:9090").
func New(baseURL string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Client{
		base:   strings.TrimRight(baseURL, "/"),
		http:   &http.Client{CheckRedirect: sameOrigin},
		logger: logger,
	}
}

// maxRedirects matches net/http's default limit.
const maxRedirects = 10

// sameOrigin follows a redirect only when it keeps the scheme and host:port
// of the original request. A reverse proxy in front of Prometheus may
// redirect within itself, but the dashboard must not be steered into
// sending requests to some other server.
func sameOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	orig := via[0].URL
	if req.URL.Scheme != orig.Scheme || req.URL.Host != orig.Host {
		return errCrossOriginRedirect
	}
	return nil
}

var errCrossOriginRedirect = errors.New("refusing cross-origin redirect")

var (
	errBadURL        = errors.New("invalid Prometheus URL")
	errTimeout       = errors.New("prometheus request timed out")
	errRequestFailed = errors.New("prometheus request failed")
)

// safeErr reduces a transport error to something safe to log. net/http's
// *url.Error carries the request URL (path and query included), and on a
// refused or malformed redirect the raw Location value, so any credential
// embedded in the configured URL or a redirect target would reach the
// logs. Only the cause is kept, and only for causes that carry no URL:
// cancellation, timeouts, our redirect refusal, and network errors, which
// name just the address.
func safeErr(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return errTimeout
	case errors.Is(err, errCrossOriginRedirect):
		return errCrossOriginRedirect
	}
	var ne *net.OpError
	if errors.As(err, &ne) {
		return fmt.Errorf("%w: %v", errRequestFailed, ne)
	}
	var te interface{ Timeout() bool }
	if errors.As(err, &te) && te.Timeout() {
		return errTimeout
	}
	return errRequestFailed
}

// Quote renders s as a PromQL string literal (PromQL accepts Go escapes), so
// a label value taken from Prometheus can never break out of a selector.
func Quote(s string) string { return strconv.Quote(s) }

type apiResponse struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Metric map[string]string   `json:"metric"`
			Value  []json.RawMessage   `json:"value"`
			Values [][]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// pair decodes a Prometheus [<unix time>, "<value>"] tuple.
func pair(raw []json.RawMessage) (float64, string, bool) {
	if len(raw) != 2 {
		return 0, "", false
	}
	var t float64
	var v string
	if json.Unmarshal(raw[0], &t) != nil || json.Unmarshal(raw[1], &v) != nil {
		return 0, "", false
	}
	return t, v, true
}

func (c *Client) get(ctx context.Context, path string, params url.Values, timeout time.Duration) (*apiResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+params.Encode(), nil)
	if err != nil {
		return nil, errBadURL // the parse error quotes the whole URL
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, safeErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prometheus returned %s", resp.Status)
	}
	var out apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("prometheus status %q", out.Status)
	}
	return &out, nil
}

// Instant runs an instant query. Any failure yields nil (and is logged);
// use Query to tell a failure from an empty result.
func (c *Client) Instant(ctx context.Context, query string) []Sample {
	out, _ := c.Query(ctx, query)
	return out
}

// Query runs an instant query, reporting failure. A failed query returns a
// nil slice and the error; a successful one a non-nil (maybe empty) slice.
func (c *Client) Query(ctx context.Context, query string) ([]Sample, error) {
	resp, err := c.get(ctx, "/api/v1/query", url.Values{"query": {query}}, instantTimeout)
	if err != nil {
		c.logger.Warn("prometheus instant query failed", "query", query, "err", err)
		return nil, err
	}
	out := make([]Sample, 0, len(resp.Data.Result))
	for _, r := range resp.Data.Result {
		s := Sample{Metric: r.Metric}
		if t, v, ok := pair(r.Value); ok {
			s.Time, s.Value = t, v
		}
		if s.Metric == nil {
			s.Metric = map[string]string{}
		}
		out = append(out, s)
	}
	return out, nil
}

// Range runs a range query over [start, end] at the given step (seconds).
// Any failure yields nil.
func (c *Client) Range(ctx context.Context, query string, start, end float64, step int) []Series {
	params := url.Values{
		"query": {query},
		"start": {strconv.FormatFloat(start, 'f', -1, 64)},
		"end":   {strconv.FormatFloat(end, 'f', -1, 64)},
		"step":  {strconv.Itoa(step)},
	}
	resp, err := c.get(ctx, "/api/v1/query_range", params, rangeTimeout)
	if err != nil {
		c.logger.Warn("prometheus range query failed", "query", query, "err", err)
		return nil
	}
	out := make([]Series, 0, len(resp.Data.Result))
	for _, r := range resp.Data.Result {
		s := Series{Metric: r.Metric, Values: make([]Point, 0, len(r.Values))}
		if s.Metric == nil {
			s.Metric = map[string]string{}
		}
		for _, raw := range r.Values {
			if t, v, ok := pair(raw); ok {
				s.Values = append(s.Values, Point{Time: t, Value: v})
			}
		}
		out = append(out, s)
	}
	return out
}

// Parallel runs fn for every key with at most maxParallel in flight and
// returns the results keyed the same way.
func Parallel[T any](keys []string, fn func(key string) T) map[string]T {
	out := make(map[string]T, len(keys))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxParallel)
	for _, k := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			v := fn(k)
			mu.Lock()
			out[k] = v
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// InstantAll runs a set of named instant queries in parallel. Failed
// queries yield nil results and are listed in failed.
func (c *Client) InstantAll(ctx context.Context, queries map[string]string) (results map[string][]Sample, failed map[string]error) {
	keys := make([]string, 0, len(queries))
	for k := range queries {
		keys = append(keys, k)
	}
	type res struct {
		samples []Sample
		err     error
	}
	all := Parallel(keys, func(k string) res {
		s, err := c.Query(ctx, queries[k])
		return res{s, err}
	})
	results = make(map[string][]Sample, len(all))
	failed = map[string]error{}
	for k, r := range all {
		results[k] = r.samples
		if r.err != nil {
			failed[k] = r.err
		}
	}
	return results, failed
}

// RangeAll runs a set of named range queries in parallel.
func (c *Client) RangeAll(ctx context.Context, queries map[string]string, start, end float64, step int) map[string][]Series {
	keys := make([]string, 0, len(queries))
	for k := range queries {
		keys = append(keys, k)
	}
	return Parallel(keys, func(k string) []Series { return c.Range(ctx, queries[k], start, end, step) })
}
