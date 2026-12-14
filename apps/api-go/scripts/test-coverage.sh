#!/usr/bin/env bash
# `pnpm --filter api-go test:coverage` (and root `pnpm test:coverage`, which CI runs): every test
# with the race detector, coverage of every package of the module counted across packages (an
# HTTP test covers the config it reads), then a failure if the total is below the floor. The test
# helper packages (internal/pgtest, internal/seattest) are left out of the count, as test/ is for
# the Node api.
# Report: apps/api-go/coverage/index.html (gitignored).
set -euo pipefail

cd "$(dirname "$0")/.."

# The last measured total, rounded down: CI fails if a change lowers coverage. Raise it when tests
# are added; never lower it to pass.
readonly MIN_COVERAGE=94

mkdir -p coverage
packages="$(go list ./... | grep -Ev '/internal/(pgtest|seattest)$' | paste -sd, -)"
go test -race -covermode=atomic -coverpkg="$packages" -coverprofile=coverage/coverage.out ./...
go tool cover -html=coverage/coverage.out -o coverage/index.html

total="$(go tool cover -func=coverage/coverage.out | awk '/^total:/ { sub(/%/, "", $3); print $3 }')"
if awk -v total="$total" -v min="$MIN_COVERAGE" 'BEGIN { exit !(total + 0 < min + 0) }'; then
  echo "test-coverage: ${total}% of statements is below the floor of ${MIN_COVERAGE}%" >&2
  exit 1
fi
echo "test-coverage: ${total}% of statements (floor ${MIN_COVERAGE}%)"
