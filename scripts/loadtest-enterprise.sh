#!/usr/bin/env bash
# Load test of an enterprise flow on the SQL connector: hires appear at once
# in a Zucchetti HR view (MariaDB or MySQL, as HR Infinity's database would
# be read) and each is written to the company's employee register (Postgres)
# by zucchetti-hires-to-company-db, with a dry run and a read-back for every
# insert. Prints throughput and run latency percentiles.
#
#   scripts/loadtest-enterprise.sh [hires] [extra turgon run flags...]
#
# Needs the temporal CLI, psql, the mysql client, a Postgres URL in
# LOADTEST_DATABASE_URL (a scratch database: the test creates dbo.employees)
# and a MySQL/MariaDB DSN in LOADTEST_MYSQL_DSN (Go driver form, e.g.
# turgon:turgon@tcp(127.0.0.1:3306)/turgon, whose user may create tables in
# that database), plus LOADTEST_MYSQL_ARGS for the mysql client (e.g.
# "-h 127.0.0.1 -u turgon -pturgon turgon").
set -euo pipefail
n=${1:-1000}
shift || true
db=${LOADTEST_DATABASE_URL:?set LOADTEST_DATABASE_URL}
my=${LOADTEST_MYSQL_DSN:?set LOADTEST_MYSQL_DSN}
read -r -a myargs <<<"${LOADTEST_MYSQL_ARGS:?set LOADTEST_MYSQL_ARGS}"
root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
pids=()
cleanup() { for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done; rm -rf "$work"; }
trap cleanup EXIT

go build -o "$work/turgon" "$root/cmd/turgon"
cp -r "$root/examples" "$work/cat"
# Measure Turgon, not the example's limits: MariaDB stands in for SQL Server.
sed -i 's|dialect: sqlserver|dialect: mysql|; s|table: turgon.v_hires|table: v_hires|' "$work/cat/connections/zucchetti-hr.yaml"
sed -i 's|dialect: sqlserver|dialect: postgres|; s|limits: {[^}]*}|limits: { maxConcurrentCalls: 32, requestsPerSecond: 2000 }|' \
  "$work/cat/connections/company-db.yaml"
sed -i 's|peakPerSecond: 2|peakPerSecond: 500|' "$work/cat/recipes/zucchetti-hires-to-company-db.yaml"
"$work/turgon" compile -c "$work/cat" zucchetti-hires-to-company-db -o "$work/spec.json" >/dev/null

mysql "${myargs[@]}" -e "DROP VIEW IF EXISTS v_hires; DROP TABLE IF EXISTS hires;
  CREATE TABLE hires (change_seq bigint AUTO_INCREMENT PRIMARY KEY, employee_id varchar(10), company varchar(10),
    first_name varchar(50), last_name varchar(50), tax_code varchar(16), hired_on date, cost_center varchar(10), job_title varchar(60));
  CREATE VIEW v_hires AS SELECT * FROM hires;"
psql -q "$db" -c "CREATE SCHEMA IF NOT EXISTS dbo" -c "DROP TABLE IF EXISTS dbo.employees" \
  -c "CREATE TABLE dbo.employees (employee_id varchar(10) PRIMARY KEY, company varchar(10) NOT NULL, first_name varchar(50),
      last_name varchar(50), tax_code char(16), hired_on date, cost_center varchar(10), job_title varchar(60), active int DEFAULT 1)"

temporal server start-dev --headless --port 7233 --ui-port 8233 >"$work/temporal.log" 2>&1 & pids+=($!)
for _ in $(seq 60); do temporal operator cluster health >/dev/null 2>&1 && break; sleep 1; done

export TURGON_SECRET_ZUCCHETTI_HR_DSN=$my TURGON_SECRET_COMPANY_DB_DSN=$db
"$work/turgon" run -s "$work/spec.json" --database-url "$db" --poll 1s "$@" >"$work/run.log" 2>&1 & pids+=($!)
sleep 3

python3 - "$n" >"$work/hires.sql" <<'PY'
import sys
n = int(sys.argv[1])
rows = ",".join(f"('M{i:06d}','ACME','Name{i}','Surname{i}','TAXCODE{i:09d}','2027-01-07','CDC{i % 9}','Role')" for i in range(n))
print(f"INSERT INTO hires (employee_id,company,first_name,last_name,tax_code,hired_on,cost_center,job_title) VALUES {rows};")
PY
start=$(date +%s.%N)
mysql "${myargs[@]}" <"$work/hires.sql"
deadline=$((SECONDS + 900))
while (( $(psql -At "$db" -c "select count(*) from dbo.employees") < n )); do
  if (( SECONDS > deadline )); then echo "not all hires were written in 15 minutes"; exit 1; fi
  sleep 0.5
done
completed="WorkflowType='turgon.integration' AND ExecutionStatus='Completed'"
while (( $(temporal workflow count --query "$completed" -o json | python3 -c 'import json,sys; print(json.load(sys.stdin)["count"])') < n )); do
  if (( SECONDS > deadline )); then echo "not all runs completed in 15 minutes"; exit 1; fi
  sleep 0.5
done
elapsed=$(echo "$(date +%s.%N) - $start" | bc)
printf '%d hires written in %.1fs: %.1f/s\n' "$n" "$elapsed" "$(echo "$n / $elapsed" | bc -l)"
temporal workflow list --query "WorkflowType='turgon.integration'" --limit "$n" -o json | python3 -c '
import datetime, json, sys
runs = json.load(sys.stdin)
t = lambda s: datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
lat = sorted((t(r["closeTime"]) - t(r["startTime"])).total_seconds() for r in runs if r.get("closeTime"))
done = sum(r["status"].endswith("COMPLETED") for r in runs)
q = lambda p: lat[int(p * (len(lat) - 1))]
print(f"{done}/{len(runs)} runs completed; latency p50 {q(.5):.2f}s p95 {q(.95):.2f}s p99 {q(.99):.2f}s")'
if grep -qi error "$work/run.log"; then
  echo "errors in the worker log:"
  grep -i error "$work/run.log" | head
  exit 1
fi
