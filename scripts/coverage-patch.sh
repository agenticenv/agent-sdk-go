#!/usr/bin/env bash
# coverage-patch.sh — fail if changed production lines are below the Codecov patch target.
#
# Usage:
#   ./scripts/coverage-patch.sh
#   ./scripts/coverage-patch.sh coverage.out
#
# Expects a Go coverage profile from:
#   go test ./... -count=1 -coverprofile=coverage.out

set -euo pipefail

profile=${1:-coverage.out}
target=40

if [ ! -f "$profile" ]; then
  echo "coverage profile not found: $profile" >&2
  exit 1
fi

base=origin/main
git rev-parse --verify "$base" >/dev/null 2>&1 || base=main
echo "==> Patch coverage vs $base"
merge=$(git merge-base HEAD "$base")
module=$(awk '/^module / { print $2; exit }' go.mod)
changed=$(mktemp)
trap 'rm -f "$changed"' EXIT

git diff -U0 --no-renames "$merge" | awk '
  /^\+\+\+ b\// { file=substr($0, 7); next }
  /^@@/ {
    if (match($0, /\+[0-9]+/)) line = substr($0, RSTART + 1, RLENGTH - 1) + 0
    next
  }
  /^\+/ && !/^\+\+\+/ { print file ":" line; line++; next }
  /^-/ && !/^---/ { next }
  { if (line) line++ }
' > "$changed"

git ls-files --others --exclude-standard -- '*.go' | while IFS= read -r file; do
  [ -n "$file" ] || continue
  awk -v file="$file" '{ print file ":" NR }' "$file" >> "$changed"
done

awk -v module="$module" -v target="$target" -v changed="$changed" '
  function ignored(file) {
    return file ~ /_test\.go$/ || file ~ /^examples\// || file ~ /^cli\// || file ~ /(^|\/)mocks\//
  }
  BEGIN {
    while ((getline line < changed) > 0) {
      split(line, a, ":")
      want[a[1] SUBSEP a[2]] = 1
      files[a[1]] = 1
    }
    close(changed)
  }
  NR == 1 && $0 ~ /^mode:/ { next }
  {
    split($1, loc, ":")
    file = loc[1]
    sub("^" module "/", "", file)
    split(loc[2], span, ",")
    split(span[1], s, ".")
    split(span[2], e, ".")
    start = s[1] + 0
    end = e[1] + 0
    count = $3 + 0
    for (ln = start; ln <= end; ln++) {
      key = file SUBSEP ln
      if (!(key in want)) continue
      seen[key] = 1
      if (count > 0) hitblk[key] = 1
      else missblk[key] = 1
    }
  }
  END {
    hit = 0
    total = 0
    for (file in files) {
      if (ignored(file) || file !~ /\.go$/) continue
      fhit = 0
      ftot = 0
      for (key in want) {
        split(key, a, SUBSEP)
        if (a[1] != file || !(key in seen)) continue
        ftot++
        total++
        if ((key in hitblk) && !(key in missblk)) {
          fhit++
          hit++
        } else {
          miss[file] = miss[file] " " a[2]
        }
      }
      if (ftot > 0) {
        printf "%s: %.2f%% (%d hit, %d missing)\n", file, 100 * fhit / ftot, fhit, ftot - fhit
        if (fhit < ftot) print "  missing lines:" miss[file]
      }
    }
    pct = (total == 0) ? 100 : 100 * hit / total
    printf "Patch coverage: %.2f%% of diff hit (target %.2f%%)\n", pct, target
    if (pct + 0 < target) exit 1
  }
' "$profile"
