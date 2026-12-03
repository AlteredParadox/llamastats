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

// The repo-root legal texts are embedded here so every distributed artifact
// carries its own license and the third-party notices for everything
// statically linked or embedded into it. The web server serves them at
// /license and /third-party-licenses (see internal/web/legal.go), and
// scripts/gen-third-party-licenses.sh regenerates the notices.

package main

// Blank import for its side effect: it enables the //go:embed directives below.
import _ "embed"

// license is the project's own license (GNU AGPL-3.0-or-later).
//
//go:embed LICENSE
var license []byte

// thirdPartyLicenses reproduces the license and copyright notices of the Go
// standard library, ApexCharts and ltstats. Regenerate with `make notices`
// after any dependency change; `make notices-check` (run by the release
// workflow) fails if the committed copy is stale.
//
//go:embed THIRD_PARTY_LICENSES.md
var thirdPartyLicenses []byte
