#!/usr/bin/env bash
# gate.sh - mirrors CI exactly. Green here = green in GitHub Actions.
# Runs Go in Docker (golang:1.26) to match CI's toolchain version exactly,
# even though Go is also installed locally. Requires Docker Desktop running.
#
# Test tiers, smallest to largest (see scripts/sanity.sh for the Sanity tier's
# own detailed doc comment):
#   1. Smoke      - step 7/7 below. Real-binary e2e: does the built binary boot
#                   and actually route real HTTP through it. Also runs as its
#                   own CI job (`smoke`), gated as `docker-main`.
#   2. Sanity     - step 4/7 below. Fast, targeted `go test` for only the
#                   packages whose .go files changed - a quick signal before
#                   spending 4-6 minutes on the full suite. Runs here and in
#                   CI's go-checks job, alongside the Regression shards.
#   3. Regression - step 5/7 below. Full `go test -race ./...`, exhaustive,
#                   unconditional, unchanged by the Sanity tier's existence.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

gorun() {
  # MSYS_NO_PATHCONV=1: disable Git Bash path conversion entirely for Docker args
  # pwd -W: explicit Windows-style path (C:/...) for the bind mount - Docker Desktop requires this
  # marbor-gomod: named volume caches Go modules across runs (no re-download each time).
  # Mounted at /go/pkg/mod, NOT /root/go/pkg/mod - golang:1.25's default GOPATH is /go
  # (confirmed via `go env GOPATH` in-container), so /root/go/pkg/mod is never read/written
  # and every run silently redownloaded the full module graph from scratch. If this volume
  # ever needs clearing (disk pressure): `docker volume rm marbor-gomod`. Safe to
  # delete anytime - it's a pure cache, gate.sh repopulates it on the next run.
  # marbor-gobuild: named volume caching compiled build objects (GOCACHE) -
  # same rationale as marbor-gomod above. Also safe to `docker volume rm`
  # anytime; it's rebuilt from scratch on the next run.
  MSYS_NO_PATHCONV=1 docker run --rm \
    -v "$(pwd -W):/app" \
    -v "marbor-gomod:/go/pkg/mod" \
    -v "marbor-gobuild:/root/.cache/go-build" \
    -w /app \
    -e GOFLAGS=-buildvcs=false \
    golang:1.26 "$@"
}

fail() { echo ""; echo "GATE RED: $*" >&2; exit 1; }

echo "=== [1/7] UI: npm ci + build ==="
if command -v powershell.exe &>/dev/null; then
  # Windows: neither 'rd /s /q' nor 'Remove-Item -Recurse' is 100% reliable
  # alone - Windows Defender or VS Code file watchers lock different packages
  # each run. Strategy: try both methods in a retry loop until the directory
  # is gone or we give up and let npm ci handle it (npm ci also cleans first,
  # and it may succeed even if our pre-delete partially failed).
  powershell.exe -NonInteractive -NoProfile -Command "
    for (\$i = 0; \$i -lt 4; \$i++) {
      if (-not (Test-Path 'ui\node_modules')) { break }
      cmd /c 'rd /s /q ui\node_modules 2>nul'
      if (-not (Test-Path 'ui\node_modules')) { break }
      Remove-Item -Path 'ui\node_modules' -Recurse -Force -ErrorAction SilentlyContinue
      if (-not (Test-Path 'ui\node_modules')) { break }
      Start-Sleep -Milliseconds 800
    }
    Set-Location ui
    npm ci; if (\$LASTEXITCODE -ne 0) { exit \$LASTEXITCODE }
    node node_modules\typescript\lib\tsc.js -b; if (\$LASTEXITCODE -ne 0) { exit \$LASTEXITCODE }
    node node_modules\vite\bin\vite.js build; if (\$LASTEXITCODE -ne 0) { exit \$LASTEXITCODE }
    npm test; exit \$LASTEXITCODE
  " || fail "UI build failed"
else
  # Linux/macOS (CI): standard approach works fine.
  rm -rf ui/node_modules 2>/dev/null || true
  (cd ui && npm ci && node node_modules/typescript/lib/tsc.js -b && node node_modules/vite/bin/vite.js build && npm test) || fail "UI build or tests failed"
fi

echo "=== [2/7] Go: vet ==="
# Docker is required from here on (gorun() runs every remaining Go step
# inside a container) - checked once, up front, via `docker info` rather
# than just `command -v docker`, so a Docker Desktop that's installed but
# not currently running is also caught here instead of producing a
# confusing "go vet failed" a moment later with no indication why.
docker info >/dev/null 2>&1 || fail "docker not available - gate.sh requires Docker Desktop running (Go steps run in a container, see ci.yml)"
gorun go vet ./... || fail "go vet failed"

echo "=== [3/7] Go: gofmt check ==="
# gofmt's own output/exit is captured separately from the grep filter below -
# a real gofmt failure (crash, missing binary in the image) must surface as
# its own gate failure, not get silently swallowed by the blanket `|| true`
# that used to wrap the whole "gofmt -l . | grep -v ..." pipeline.
gofmt_out=$(gorun gofmt -l .) || fail "gofmt itself failed to run"
# Exclude gitignored worktrees/backups (local tooling directories) - CI's clean
# checkout never has them, so scanning them here only surfaces stale local artifacts, not real
# formatting issues.
# grep's own "no lines matched" exit (1) is expected and fine to ignore here - it just means
# zero unformatted files survived the filter, a legitimate empty result, not a tool error.
unformatted=$(echo "$gofmt_out" | grep -v -e '^\.claude/' -e '^\./\.claude/' -e '^\.local/' -e '^\./\.local/' || true)
if [ -n "$unformatted" ]; then
  echo "Not gofmt-formatted:"; echo "$unformatted"
  fail "gofmt check failed"
fi

echo "=== [4/7] Go: sanity (targeted changed-package tests) ==="
gorun bash scripts/sanity.sh || fail "sanity test failed"

echo "=== [5/7] Go: test -race ==="
gorun go test -race -timeout 900s ./... || fail "go test failed"

echo "=== [6/7] Go: govulncheck ==="
gorun sh -c "go install golang.org/x/vuln/cmd/govulncheck@v1.7.0 && govulncheck ./..." || fail "govulncheck failed"

echo "=== [7/7] Smoke test (mirrors ci.yml's smoke job) ==="
bash scripts/smoke.sh || fail "smoke test failed"

echo ""
echo "=== GATE GREEN ==="
