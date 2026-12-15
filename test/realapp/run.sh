#!/usr/bin/env bash
# Runs Redmine behind the proxy, uses it, analyzes the traffic and proves two races.
# Clean up with: docker compose -f test/realapp/docker-compose.yml down -v
set -euo pipefail
cd "$(dirname "$0")"

# The login that every new Redmine has.
ADMIN_AUTH="Basic $(printf admin:admin | base64)"
export ADMIN_AUTH

docker compose up -d --build --wait
docker compose exec -T redmine bundle exec rake redmine:load_default_data REDMINE_LANG=en
docker compose exec -T postgres psql -U redmine -v ON_ERROR_STOP=1 <setup.sql
docker compose restart redmine # it caches settings
docker compose up -d --wait
go run ./load "$@"
docker compose run --rm -T interleave confirm --config /realapp/interleave.yaml --format json >../../report.json
docker compose run --rm -T interleave report --format text /dev/stdin <../../report.json >../../report.txt
docker compose stop proxy
docker compose logs proxy --no-log-prefix | tail -1
head -40 ../../report.txt
