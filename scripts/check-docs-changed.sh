#!/usr/bin/env bash
set -euo pipefail

# Prek hides unstaged edits. In CI the index holds the checked-out PR merge.
base=$(git rev-parse --verify --end-of-options "${1:?expected base commit}^{commit}")
paths=$(mktemp)
trap 'rm -f "$paths"' EXIT
git diff --cached --name-only --diff-filter=ACMR -z "$base" -- '*.md' > "$paths"

# With no paths kennlint would check every tracked page.
files=()
while IFS= read -r -d '' path; do
  files+=("$path")
done < "$paths"
if ((${#files[@]} == 0)); then
  exit 0
fi

if ! go run go.kenn.io/kit/cmd/kennlint@v0.71.0 frontmatter -changed "$base" -- "${files[@]}"; then
  echo 'Follow https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md to add missing headers or update generated.by and generated.at, then stage the fixes.' >&2
  exit 1
fi
