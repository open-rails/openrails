#!/usr/bin/env bash
# Local and CI entrypoint for the selected critical replacement and static checks.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOWORK=off
export GOMAXPROCS=${GOMAXPROCS:-2}
modules=()
while IFS= read -r mod; do modules+=("$(dirname "$mod")"); done < <(git ls-files go.mod '*/go.mod')
in_modules() {
  local module
  for module in "${modules[@]}"; do (cd "$module" && "$@"); done
}
# Static guards: one command each.
guards() {
  bash scripts/check-image-digests.sh
  go -C tools run ./contracts lint
  go -C tools run ./contracts docs
  go -C server test -run '^TestExamples$' ./internal/hostconfig
  gofmt_clean
}
gofmt_clean() {
  local files=() unformatted
  while IFS= read -r -d '' file; do
    [[ -e "$file" ]] && files+=("$file")
  done < <(git ls-files -z '*.go')
  unformatted="$(printf '%s\0' "${files[@]}" | xargs -0 --no-run-if-empty gofmt -l)"
  if [[ -n "$unformatted" ]]; then
    printf 'Run gofmt on:\n%s\n' "$unformatted" >&2
    return 1
  fi
}
build() {
  in_modules go build -o /dev/null ./...
}
# go vet and OpenRails' analyzers over every module with every build tag.
vet() {
  go -C tools run ./lint
}
# Package tests need nothing outside their process. A test that needs
# PostgreSQL, Redis, Vault or a fixture process is tagged integration.
unit() {
  local module packages
  for module in "${modules[@]}"; do
    # A module of only tagged tests (critical/server-fixture) has none.
    packages="$(cd "$module" && go list ./...)"
    [[ -z "$packages" ]] || (cd "$module" && go test ./...)
  done
}
# The SDK and both consuming apps share this one SDK build. E2E behavior
# runs only in critical/public_sdk_test.go against its real service fixture.
browser_build() {
  pnpm --dir web/billing-ui install --frozen-lockfile --ignore-scripts
  pnpm --dir web/billing-ui critical:build
  local project
  for project in web/console web/pay; do
    pnpm --dir "$project" install --frozen-lockfile --ignore-scripts
    pnpm --dir "$project" build
    test -f "$project/dist/index.html"
  done
}
browser() {
  browser_build
  pnpm --dir web/billing-ui critical:static
  pnpm --dir web/billing-ui contract:check
  git diff --exit-code -- web/console/dist/.gitkeep web/pay/dist/.gitkeep
  pnpm --dir web/console lint
}
chart() {
  local helm="${HELM:-helm}" dir=deploy/helm/openrails values
  # A checkout's appVersion is latest, which renders only with a tag or digest.
  for values in "$dir/values.yaml" "$dir/ci/full-values.yaml"; do
    "$helm" lint --strict "$dir" -f "$values" --set-string image.tag=v0.0.0
    "$helm" template openrails "$dir" -f "$values" --set-string image.tag=v0.0.0 >/dev/null
  done
}
case "${1:-all}" in
  guards) guards ;;
  build) build ;;
  vet) vet ;;
  unit) unit ;;
  browser) browser ;;
  browser-build) browser_build ;;
  chart) chart ;;
  all)
    : "${OPENRAILS_CRITICAL_DSN:?Set an owned disposable PostgreSQL URL}"
    guards; build; vet; unit; browser; chart
    bash scripts/critical-tests.sh
    ;;
  *) echo 'usage: scripts/check.sh [guards|build|vet|unit|browser|browser-build|chart|all]' >&2; exit 2 ;;
esac
