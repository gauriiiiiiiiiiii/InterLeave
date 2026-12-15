#!/usr/bin/env bash
# Runs the whole demo: start, traffic, analysis with proof, HTML report.
# Fails if the result is not the expected one, so CI uses it as a smoke test.
set -euo pipefail
cd "$(dirname "$0")/.."

docker compose up -d --build
for _ in $(seq 60); do
  curl -sf localhost:8090/healthz >/dev/null && break
  sleep 1
done
docker compose run --rm loadgen
docker compose run --rm -T interleave confirm --config /shop/interleave.yaml --format json >report.json
docker compose run --rm -T interleave report --format text /dev/stdin <report.json | tee report.txt
docker compose run --rm -T interleave report --format html /dev/stdin <report.json >report.html

confirmed=$(grep -c '^[0-9]*\. \[CONFIRMED\]' report.txt)
fixed=$(grep -c '^  \[\(SAFE\|NOT REPRODUCED\)\]' report.txt)
if [ "$confirmed" != 6 ] || [ "$fixed" != 6 ]; then
  echo "expected 6 confirmed races and 6 fixes that hold, got $confirmed and $fixed" >&2
  exit 1
fi
echo "All 6 planted races confirmed, all 6 fixes hold. Open report.html for details."
