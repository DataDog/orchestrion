#!/usr/bin/env bash
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

# Select one target github.com/DataDog/dd-trace-go/v2 version for all modules.
# Use the latest stable release, unless any module already requires a higher
# published version (such as a release candidate). Resolve one shared target
# across all modules instead of using per-module "@upgrade", so every module
# stays aligned when one module pins a newer release candidate.

set -euo pipefail

readonly MODULE_PATH='github.com/DataDog/dd-trace-go/v2'

# "go list -m -versions" prints published non-retracted versions in semver order.
raw_versions="$(go list -f '{{range .Versions}}{{.}}{{"\n"}}{{end}}' -m -versions "${MODULE_PATH}")"
versions=()
while IFS= read -r v; do
  if [[ -n "${v}" ]]; then
    versions+=("${v}")
  fi
done <<<"${raw_versions}"

if ((${#versions[@]} == 0)); then
  echo "::error title=no dd-trace-go versions::go list returned no versions for ${MODULE_PATH}" >&2
  exit 1
fi

rank() {
  local i
  for i in "${!versions[@]}"; do
    if [[ "${versions[$i]}" == "$1" ]]; then
      echo "${i}"
      return 0
    fi
  done
  return 1
}

version="$(printf '%s\n' "${versions[@]}" | grep -v -- '-' | tail -n 1)"
best="$(rank "${version}")"

gomods_file="$(mktemp)"
trap 'rm -f "${gomods_file}"' EXIT
find . -iname go.mod -not -path './_docs/themes/**' -not -path './internal/pin/testdata/**' -print0 >"${gomods_file}"

while IFS= read -r -d '' gomod; do
  required="$(go -C="$(dirname "${gomod}")" mod edit -json | jq -r --arg mod "${MODULE_PATH}" '.Require[]? | select(.Path == $mod) | .Version')"
  [[ -z "${required}" ]] && continue
  if ! idx="$(rank "${required}")"; then
    echo "::error title=unknown dd-trace-go version::${gomod} requires ${MODULE_PATH} ${required}, which is not a published version" >&2
    exit 1
  fi
  if ((idx > best)); then
    best="${idx}"
    version="${required}"
  fi
done <"${gomods_file}"

printf '%s\n' "${version}"
