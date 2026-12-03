#!/bin/bash
# Stamps the AGPL-3.0-or-later notice on every first-party source file, or
# with --check reports the ones missing it (used by `make license-check`).
#
# Scope is FIRST-PARTY SOURCE only: .go (tests included) and the hand-written
# pages. Deliberately NOT stamped: build tooling (Makefile, Dockerfile, these
# scripts — they carry a descriptive comment instead) and vendored code
# (apexcharts.min.js is MIT and keeps its own header; see third_party/).
#
# Comment syntax per type:
#   .go/.js   //          plain line comments
#   .css      /* … */     block comment
#   .html     <!-- -->    the pages are served as-is, so a plain HTML comment,
#             placed after the <!DOCTYPE html> line so the doctype stays
#             first. The two pages also carry the ltstats (GPL-3.0) credit
#             in that comment; it was written by hand, not by this script.
#
# Usage: scripts/license-headers.sh [--check]
set -euo pipefail
export LC_ALL=C
cd "$(git rev-parse --show-toplevel)"

CHECK=0
[[ "${1:-}" == "--check" ]] && CHECK=1

MARKER="GNU Affero General Public License"
YEAR=2026
HOLDER="AlteredParadox"
TAGLINE="llamastats — a Prometheus node-exporter dashboard."

# body <line-prefix>: the notice, each line prefixed (trailing space trimmed).
body() {
	local p=$1
	printf '%s\n' \
		"$p$TAGLINE" \
		"${p}Copyright (C) $YEAR $HOLDER" \
		"$p" \
		"${p}This program is free software: you can redistribute it and/or modify it" \
		"${p}under the terms of the GNU Affero General Public License as published by" \
		"${p}the Free Software Foundation, either version 3 of the License, or (at your" \
		"${p}option) any later version." \
		"$p" \
		"${p}This program is distributed in the hope that it will be useful, but WITHOUT" \
		"${p}ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or" \
		"${p}FITNESS FOR A PARTICULAR PURPOSE. See the GNU Affero General Public License" \
		"${p}for more details." \
		"$p" \
		"${p}You should have received a copy of the GNU Affero General Public License" \
		"${p}along with this program. If not, see <https://www.gnu.org/licenses/>." \
		| sed 's/[[:space:]]*$//'
}

header_for() {
	case "$1" in
	*.go | *.js) body '// ' ;;
	*.css) { echo '/*'; body ' * '; echo ' */'; } ;;
	*.html) { echo '<!--'; body ''; echo '-->'; } ;;
	*) return 1 ;;
	esac
}

# Tracked, first-party, stampable files.
files() {
	git ls-files -- '*.go' '*.js' '*.css' '*.html' ':!:*.min.js'
}

missing=()
stamped=0
while IFS= read -r f; do
	[[ -z "$f" ]] && continue
	if head -20 "$f" | grep -qF "$MARKER"; then continue; fi
	if [[ "$CHECK" = 1 ]]; then
		missing+=("$f")
		continue
	fi
	hdr=$(header_for "$f") || continue
	tmp=$(mktemp)
	if [[ "$f" == *.html ]] && head -1 "$f" | grep -qi '^<!doctype'; then
		{ head -1 "$f"; printf '%s\n' "$hdr"; tail -n +2 "$f"; } >"$tmp"
	else
		{ printf '%s\n\n' "$hdr"; cat "$f"; } >"$tmp"
	fi
	mv "$tmp" "$f"
	stamped=$((stamped + 1))
done < <(files)

if [[ "$CHECK" = 1 ]]; then
	if ((${#missing[@]})); then
		printf 'FAIL: missing the AGPL notice (run scripts/license-headers.sh):\n' >&2
		printf '  %s\n' "${missing[@]}" >&2
		exit 1
	fi
	echo "license-headers: all first-party sources carry the AGPL notice"
	exit 0
fi
echo "license-headers: stamped $stamped file(s)"
