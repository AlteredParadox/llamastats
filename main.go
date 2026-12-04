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
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"llamastats/internal/prom"
	"llamastats/internal/web"
)

// version is stamped at build time via -ldflags "-X main.version=..."
// (see the Makefile and .github/workflows/release.yml); an unstamped build
// reports "dev". It is logged at startup and used by /source to pin the
// AGPL §13 source offer to the running release.
var version = "dev"

// envOr returns the environment variable key, or def when unset/empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// splitList splits a comma-separated list, dropping empty entries.
func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// redactURL reduces a URL to its origin (scheme://host:port) for logging:
// userinfo, path and query may all hold credentials. A URL that does not
// parse is not logged at all, since it may still hold a secret.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(unparseable URL)"
	}
	return u.Scheme + "://" + u.Host
}

// newHTTPServer wires the dashboard to a Prometheus server.
func newHTTPServer(addr, promURL string, allowedHosts []string, hostSuffix string, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr: addr,
		Handler: web.New(web.Deps{
			Prom:               prom.New(promURL, logger),
			Logger:             logger,
			Version:            version,
			License:            license,
			ThirdPartyLicenses: thirdPartyLicenses,
			AllowedHosts:       allowedHosts,
			HostSuffix:         hostSuffix,
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// A year-long detail view runs range queries with a 30s timeout.
		WriteTimeout:   60 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20, // 1 MiB
	}
}

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	addr := flag.String("addr", envOr("LISTEN_ADDR", ":8080"), "HTTP listen address (env LISTEN_ADDR)")
	promURL := flag.String("prometheus", envOr("PROMETHEUS_URL", "http://localhost:9090"), "Prometheus base URL (env PROMETHEUS_URL)")
	hosts := flag.String("allowed-hosts", os.Getenv("ALLOWED_HOSTS"), "comma-separated Host names to answer; empty accepts any (env ALLOWED_HOSTS)")
	suffix := flag.String("host-suffix", os.Getenv("HOST_SUFFIX"), "domain dropped from instance labels in host names and URLs, e.g. example.net (env HOST_SUFFIX)")
	flag.Parse()

	if *showVersion {
		fmt.Println("llamastats", version)
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	allowed := splitList(*hosts)
	logger.Info("llamastats starting", "version", version, "prometheus", redactURL(*promURL), "allowed_hosts", allowed, "host_suffix", *suffix)

	srv := newHTTPServer(*addr, *promURL, allowed, *suffix, logger)

	errc := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", *addr)
		errc <- srv.ListenAndServe()
	}()

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server", "err", err)
			os.Exit(1)
		}
	case <-sigc:
		logger.Info("shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}
