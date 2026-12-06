#!/bin/sh
# coverage-gate.sh — fail when any package is below the statement coverage
# floor (plan D8: 80% per package).
#
# Usage: scripts/coverage-gate.sh [cover.out] [floor]
#
# cover.out comes from "go test -coverprofile=cover.out ./..." (no
# -coverpkg: each package counts only its own tests). Since Go 1.22 a
# package without test files is in the profile with 0% coverage, so it
# fails the gate. Excluded, as the plan says: the generated api/goi/v1,
# examples/*, and the module's main package. A package with no statements
# (only interfaces, types or constants) has nothing to cover and is
# skipped explicitly. Prints a per-package table either way.
set -eu

profile="${1:-cover.out}"
floor="${2:-${COVERAGE_FLOOR:-80}}"

if [ ! -f "$profile" ]; then
	echo "coverage-gate: profile $profile not found; run: go test -coverprofile=$profile ./..." >&2
	exit 2
fi

module="$(go list -m)"

awk -v module="$module" -v floor="$floor" '
	# The profile starts with a "mode:" line; concatenated profiles repeat
	# it, so skip it wherever it appears.
	/^mode:/ { next }
	{
		# file:startLine.startCol,endLine.endCol numStmts count
		split($1, loc, ":")
		file = loc[1]
		pkg = file
		sub(/\/[^\/]*$/, "", pkg)
		key = $1
		stmts[key] = $2
		pkgOf[key] = pkg
		# The same block can appear more than once; it is covered if any
		# occurrence ran.
		if ($3 > 0) hit[key] = 1
	}
	END {
		for (key in stmts) {
			p = pkgOf[key]
			total[p] += stmts[key]
			if (key in hit) covered[p] += stmts[key]
		}
		n = 0
		for (p in total) names[++n] = p
		# sort the package names (insertion sort; the list is short)
		for (i = 2; i <= n; i++) {
			v = names[i]
			for (j = i - 1; j >= 1 && names[j] > v; j--) names[j + 1] = names[j]
			names[j + 1] = v
		}
		fail = 0
		printf "%-50s %10s %8s  %s\n", "package", "statements", "covered", "result"
		for (i = 1; i <= n; i++) {
			p = names[i]
			# Strip the module prefix as a literal string: the module path
			# may hold regex metacharacters (".", "+"), so sub() is unsafe.
			rel = p
			if (p == module) rel = "."
			else if (index(p, module "/") == 1) rel = substr(p, length(module) + 2)
			if (p == module || rel ~ /^api\/goi\/v1(\/|$)/ || rel ~ /^examples(\/|$)/) {
				printf "%-50s %10d %8s  %s\n", rel, total[p], "-", "excluded"
				continue
			}
			if (total[p] == 0) {
				printf "%-50s %10d %8s  %s\n", rel, 0, "-", "skipped (no statements)"
				continue
			}
			pct = 100 * covered[p] / total[p]
			result = "ok"
			if (pct + 0 < floor + 0) { result = "BELOW " floor "%"; fail = 1 }
			printf "%-50s %10d %7.1f%%  %s\n", rel, total[p], pct, result
		}
		if (n == 0) { print "coverage-gate: no packages in the profile" > "/dev/stderr"; exit 2 }
		if (fail) { printf "coverage-gate: some packages are below %s%%\n", floor; exit 1 }
		printf "coverage-gate: every package is at or above %s%%\n", floor
	}
' "$profile"
