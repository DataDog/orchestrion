#!/usr/bin/env bats
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

setup() {
  bats_require_minimum_version 1.5.0
  export SCRIPT="${BATS_TEST_DIRNAME}/dd-trace-go-version.sh"
  export FIXTURE="${BATS_TEST_TMPDIR}/repo"
  mkdir -p "${FIXTURE}"
  cd "${FIXTURE}" || return
  export TEST_VERSIONS=$'v2.11.0\nv2.12.0-rc.1\nv2.12.0\nv2.13.0-rc.1\nv2.13.0-rc.2'
  unset TEST_GO_LIST_FAIL
  export -f go
}

add_module() {
  local path="$1" version="${2:-}"
  mkdir -p "$(dirname "${path}")"
  if [[ -z "${version}" ]]; then
    printf 'module example.com/test\n\ngo 1.26.0\n' >"${path}"
  else
    printf 'module example.com/test\n\ngo 1.26.0\n\nrequire github.com/DataDog/dd-trace-go/v2 %s\n' "${version}" >"${path}"
  fi
}

go() {
  if [[ "$1" == list ]]; then
    if [[ -n "${TEST_GO_LIST_FAIL:-}" ]]; then
      printf 'mock go list failure\n' >&2
      return 1
    fi
    printf '%s\n' "${TEST_VERSIONS}"
    return 0
  fi
  if [[ "$1" == -C=* && "$2" == mod && "$3" == edit && "$4" == -json ]]; then
    local dir="${1#-C=}" version
    version="$(awk '$1 == "require" && $2 == "github.com/DataDog/dd-trace-go/v2" { print $3 }' "${dir}/go.mod")"
    if [[ -z "${version}" ]]; then
      printf '{"Require":null}\n'
    else
      printf '{"Require":[{"Path":"github.com/DataDog/dd-trace-go/v2","Version":"%s"}]}\n' "${version}"
    fi
    return 0
  fi
  printf 'unexpected go invocation: %s\n' "$*" >&2
  return 99
}

@test "selects latest stable release when all modules pin older versions" {
  add_module go.mod v2.11.0
  add_module samples/go.mod v2.12.0-rc.1
  run -0 "${SCRIPT}"
  [[ "${output}" == 'v2.12.0' ]]
}

@test "preserves a release candidate newer than the latest stable release" {
  add_module go.mod v2.13.0-rc.1
  add_module _docs/go.mod v2.13.0-rc.1
  run -0 "${SCRIPT}"
  [[ "${output}" == 'v2.13.0-rc.1' ]]
}

@test "picks the highest required version across multiple modules" {
  add_module go.mod v2.11.0
  add_module instrument/go.mod v2.13.0-rc.1
  add_module _docs/go.mod v2.13.0-rc.2
  run -0 "${SCRIPT}"
  [[ "${output}" == 'v2.13.0-rc.2' ]]
}

@test "skips modules without a require block" {
  add_module go.mod v2.11.0
  add_module test/e2e/testdata/compileloop/go.mod
  run -0 "${SCRIPT}"
  [[ "${output}" == 'v2.12.0' ]]
}

@test "fails clearly when a module requires an unpublished version" {
  add_module go.mod v2.99.0-unreleased
  run -1 --separate-stderr "${SCRIPT}"
  [[ -z "${output}" ]]
  [[ "${stderr}" == *'::error title=unknown dd-trace-go version::./go.mod requires github.com/DataDog/dd-trace-go/v2 v2.99.0-unreleased, which is not a published version'* ]]
}

@test "ignores go.mod files under _docs/themes and internal/pin/testdata" {
  add_module go.mod v2.11.0
  add_module _docs/themes/theme/go.mod v2.99.0-unreleased
  add_module internal/pin/testdata/relative-replace/dep/go.mod v2.99.0-unreleased
  run -0 "${SCRIPT}"
  [[ "${output}" == 'v2.12.0' ]]
}

@test "propagates go list failure" {
  add_module go.mod v2.11.0
  run ! env TEST_GO_LIST_FAIL=1 "${SCRIPT}"
  [[ "${output}" == *'mock go list failure'* ]]
}

@test "propagates find failure" {
  add_module go.mod v2.11.0
  find() {
    printf 'mock find failure\n' >&2
    return 1
  }
  export -f find
  run ! "${SCRIPT}"
  [[ "${output}" == *'mock find failure'* ]]
}
