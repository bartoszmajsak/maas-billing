#!/usr/bin/env bash
  set -euo pipefail

  CONTAINER_ENGINE="${CONTAINER_ENGINE:-podman}"
  CONTAINER_NAME="maas-test"
  PG_PORT="${PG_PORT:-5432}"
  PG_IMAGE="docker.io/library/postgres:16.16@sha256:8c56a5f8982cf54400049fdfa1887ac6c3894f9a3c2e1c96646a69a7b9751084"
  MAX_RETRIES=30

  cleanup() {
      if [ "$?" -ne 0 ]; then
          "$CONTAINER_ENGINE" logs --tail 200 "$CONTAINER_NAME" || true
      fi
      echo "Cleaning up..."
      "$CONTAINER_ENGINE" stop "$CONTAINER_NAME" 2>/dev/null || true
      "$CONTAINER_ENGINE" rm -v "$CONTAINER_NAME" 2>/dev/null || true
  }
  trap cleanup EXIT

  # Remove any leftover container from a prior run
  "$CONTAINER_ENGINE" rm -f -v "$CONTAINER_NAME" 2>/dev/null || true

  echo "Starting PostgreSQL container..."
  "$CONTAINER_ENGINE" run --name "$CONTAINER_NAME" \
      -e POSTGRES_PASSWORD="postgres" \
      -p "127.0.0.1:${PG_PORT}:5432" \
      -d "$PG_IMAGE"

  echo "Waiting for PostgreSQL readiness..."
  for i in $(seq 1 "$MAX_RETRIES"); do
      # The server that runs during the initialization of the image listens on the socket only.
      if "$CONTAINER_ENGINE" exec "$CONTAINER_NAME" pg_isready -h 127.0.0.1 -U postgres -q 2>/dev/null; then
          echo "PostgreSQL ready after ${i}s"
          break
      fi
      if [ "$i" -eq "$MAX_RETRIES" ]; then
          echo "PostgreSQL failed to start after ${MAX_RETRIES}s"
          exit 1
      fi
      sleep 1
  done

  # The role of the image is a superuser. With it, a migration that needs one would pass.
  "$CONTAINER_ENGINE" exec "$CONTAINER_NAME" psql -U postgres -c "CREATE ROLE maas LOGIN CREATEDB PASSWORD 'maas@test' IN ROLE pg_signal_backend"

  echo "Running integration tests..."
  export TEST_DATABASE_URL="postgres://maas:maas%40test@127.0.0.1:${PG_PORT}/postgres?sslmode=disable"
  make -C "$(git rev-parse --show-toplevel)/maas-api" test-postgres
