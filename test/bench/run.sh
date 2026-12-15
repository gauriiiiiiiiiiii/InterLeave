#!/usr/bin/env bash
# Measures what the proxy costs: pgbench directly against Postgres and through
# the proxy in each mode. Rounds alternate between the modes, so that a slow
# moment of the machine hits all of them.
# Usage: test/bench/run.sh [rounds] [seconds per run]
set -euo pipefail
cd "$(dirname "$0")/../.."
rounds=${1:-3} seconds=${2:-10}
net=interleave-bench
modes=(direct plain events log control)

cleanup() {
  docker rm -f $net-postgres "${modes[@]/#/$net-}" >/dev/null 2>&1 || true
  docker network rm $net >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

docker build -q --target interleave -t interleave . >/dev/null
docker network create $net >/dev/null
docker run -d --name $net-postgres --network $net -e POSTGRES_PASSWORD=bench postgres:16 >/dev/null
until docker exec $net-postgres pg_isready -h 127.0.0.1 -U postgres >/dev/null; do sleep 0.5; done
docker exec $net-postgres pgbench -U postgres -i -s 10 -q postgres 2>/dev/null

start_proxy() { docker run -d --name "$net-$1" --network $net interleave proxy --listen :6433 --upstream $net-postgres:5432 "${@:2}" >/dev/null; }
start_proxy plain --quiet
start_proxy events --quiet --events events.jsonl
start_proxy log
start_proxy control --quiet --control :6434

# Prints: transactions per second, p50 and p99 latency in ms.
measure() { # host port pgbench-flags...
  docker run --rm --network $net -e PGPASSWORD=bench --entrypoint bash postgres:16 -c "
    cd /tmp && pgbench -h $1 -p $2 -U postgres ${*:3} -M prepared -T $seconds -l postgres 2>/dev/null | awk '/^tps/ {printf \"%.0f \", \$3}'
    cat pgbench_log.* | awk '{print \$3}' | sort -n | awk '{v[NR]=\$1} END {printf \"%.3f %.3f\n\", v[int(NR*0.50)]/1000, v[int(NR*0.99)]/1000}'"
}

echo "mode workload clients round tps p50_ms p99_ms"
for round in $(seq "$rounds"); do
  for workload in "select 1 -S" "select 8 -S" "tpcb 8 -b tpcb-like"; do
    read -r name clients flags <<<"$workload"
    for mode in "${modes[@]}"; do
      host="$net-$mode" port=6433
      if [ "$mode" = direct ]; then host=$net-postgres port=5432; fi
      echo "$mode $name $clients $round $(measure "$host" "$port" $flags -c "$clients" -j "$clients")"
    done
  done
done
for mode in "${modes[@]:1}"; do
  docker stop "$net-$mode" >/dev/null
  echo "# $mode: $(docker logs "$net-$mode" 2>&1 | tail -1 | grep -o 'connections=.*')"
done
