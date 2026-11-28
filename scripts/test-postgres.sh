#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

container=$(docker run --rm -d \
  --label credential-tier-router.test=postgres \
  -e POSTGRES_USER=credential_tiers_test \
  -e POSTGRES_PASSWORD=synthetic_test_password \
  -p 127.0.0.1::5432 \
  "${POSTGRES_TEST_IMAGE:-postgres:17-alpine}")
trap 'docker rm -fv "$container" >/dev/null 2>&1 || true' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

for ((i = 0; i < 60; i++)); do
  if docker exec "$container" pg_isready -q -h 127.0.0.1 -U credential_tiers_test; then
    break
  fi
  if ((i == 59)); then
    docker logs "$container" >&2
    exit 1
  fi
  sleep 1
done

docker exec "$container" psql -X -v ON_ERROR_STOP=1 -U credential_tiers_test -d postgres \
  -c "CREATE ROLE tiers_runtime LOGIN PASSWORD 'synthetic_runtime_password'" >&2
address=$(docker port "$container" 5432/tcp)
export CREDENTIAL_TIER_ROUTER_TEST_ADMIN_DSN="postgres://credential_tiers_test:synthetic_test_password@${address}/postgres?sslmode=disable"
export CREDENTIAL_TIER_ROUTER_TEST_POSTGRES_DSN="postgres://tiers_runtime:synthetic_runtime_password@${address}/postgres?sslmode=disable"
go test -race -count=1 -run '^TestPostgresIntegration' -v -json "$@" .
