#!/usr/bin/env bash
# perf-gate.sh — Wave 4 Fleet Performance & Stability Regression Gate for hanzoai/cloud.
#
# Runs four deterministic, offline -race suites and emits a machine-readable JSON
# receipt comparing measured metrics against the Wave 4 baseline thresholds:
#   - idle_cpu_millicores       <= 100  (<=100m idle CPU budget)
#   - idle_pg_conns             <= 32   (<=32 idle PG connections)
#   - full_tenant_polling_scans <= 0    (0 full-tenant polling scans)
#   - local_health_p95_ms       <= 10   (<=10ms local /v1/health p95)
#
# Usage:
#   scripts/perf-gate.sh [--out <receipt.json>]
#
# Exit codes:
#   0  All suites passed and all baseline thresholds satisfied.
#   1  One or more suites failed, a required metric was missing, or a threshold was breached.
set -euo pipefail

OUT_PATH="${PERF_GATE_RECEIPT:-}"
while [ $# -gt 0 ]; do
	case "$1" in
	--out)
		OUT_PATH="${2:?--out requires a path}"
		shift 2
		;;
	--out=*)
		OUT_PATH="${1#--out=}"
		shift
		;;
	-h | --help)
		sed -n '2,18p' "$0"
		exit 0
		;;
	*)
		echo "perf-gate.sh: unknown argument: $1" >&2
		exit 2
		;;
	esac
done

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

export GOWORK=off
export GOMAXPROCS="${GOMAXPROCS:-2}"
export CLOUD_KMS_MASTER_KEY_REF="${CLOUD_KMS_MASTER_KEY_REF:-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=}"
export CONSOLE_CSRF_KEY="${CONSOLE_CSRF_KEY:-ZGV2LWNzcmYta2V5LWZvci10ZXN0cy1vbmx5LTAwMDA=}"

RUN_PREFIX=()
if command -v nice >/dev/null 2>&1; then
	RUN_PREFIX+=(nice -n19)
fi
if command -v ionice >/dev/null 2>&1; then
	RUN_PREFIX+=(ionice -c3)
fi

TMPDIR_GATE="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_GATE"' EXIT

SUITES_FILE="$TMPDIR_GATE/suites.jsonl"
METRICS_FILE="$TMPDIR_GATE/metrics.jsonl"
: >"$SUITES_FILE"
: >"$METRICS_FILE"

run_suite() {
	local name="$1"
	shift
	local log="$TMPDIR_GATE/${name}.log"
	local start_ms end_ms dur_ms status="pass" rc=0
	start_ms="$(python3 -c 'import time; print(int(time.time()*1000))')"
	if "${RUN_PREFIX[@]}" "$@" >"$log" 2>&1; then
		rc=0
		status="pass"
	else
		rc=$?
		status="fail"
	fi
	end_ms="$(python3 -c 'import time; print(int(time.time()*1000))')"
	dur_ms=$((end_ms - start_ms))

	# Extract any PERF_METRIC JSON payloads logged by tests.
	python3 - "$log" "$name" "$METRICS_FILE" <<'PY'
import json, re, sys
log_path, suite_name, out_path = sys.argv[1], sys.argv[2], sys.argv[3]
pat = re.compile(r'PERF_METRIC\s+(\{.*\})')
with open(log_path, 'r', encoding='utf-8', errors='replace') as fh, open(out_path, 'a', encoding='utf-8') as out:
    for line in fh:
        m = pat.search(line)
        if not m:
            continue
        try:
            obj = json.loads(m.group(1))
        except json.JSONDecodeError:
            continue
        obj["suite"] = suite_name
        out.write(json.dumps(obj, sort_keys=True) + "\n")
PY

	python3 - "$name" "$status" "$rc" "$dur_ms" "$log" "$SUITES_FILE" <<'PY'
import json, sys
name, status, rc, dur_ms, log_path, out_path = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), sys.argv[5], sys.argv[6]
tail = ""
if status != "pass":
    with open(log_path, "r", encoding="utf-8", errors="replace") as fh:
        lines = fh.readlines()
    tail = "".join(lines[-40:])
rec = {"name": name, "status": status, "exit_code": rc, "duration_ms": dur_ms}
if tail:
    rec["failure_tail"] = tail
with open(out_path, "a", encoding="utf-8") as out:
    out.write(json.dumps(rec, sort_keys=True) + "\n")
PY

	if [ "$status" != "pass" ]; then
		echo "[perf-gate] FAIL suite=$name (exit=$rc, ${dur_ms}ms)" >&2
		tail -n 30 "$log" >&2
	else
		echo "[perf-gate] PASS suite=$name (${dur_ms}ms)" >&2
	fi
}

# 1. Idle CPU/alloc & local /v1/health p95 latency regression budget
run_suite "idle_budget" \
	go test -race -v -count=1 ./cmd/cloud/host \
	-run 'TestPprofServerZeroGoroutineLeak|TestWave4IdleCPUBudgetAndAllocs|TestWave4LocalHealthP95Latency'

# 2. Connection-leak & bounded SQL pool budget
run_suite "sql_pool_bounded" \
	bash -c '
		set -euo pipefail
		go test -race -v -count=1 ./internal/driver/postgres -run "TestLimiterWaitsThenGivesUp|TestWave4BoundedPoolBudgetAndZeroSlotLeak|TestSchemaNamesOneStore"
		go test -race -v -count=1 ./manifest -run "TestTheProductionBudgetCoversEveryOwner|TestTheHostDividesTheReplicasBudgetAmongItsChildren"
	'

# 3. Retry-amplification & circuit-breaker fault-injection + zero full-tenant polling
run_suite "retry_breaker_fault" \
	bash -c '
		set -euo pipefail
		go test -race -v -count=1 ./internal/driver/datastore -run "TestBreaker|TestMirrorFault"
		go test -race -v -count=1 ./apps/event -run "TestWarehouseWriterBreakerBoundsClickHouseOverload"
		go test -race -v -count=1 ./apps/o11y -run "TestRowBufferIdleZeroWakeupsAndBreakerSuppression|TestMetricBufferIdleZeroAndBreaker"
		go test -race -v -count=1 ./apps/commerce -run "TestHealAllWatchedCollisionsSinglePassAcrossAssets|TestQueryAllOrgIntentsZeroFullTenantPolling"
	'

# 4. Tenant isolation & manifest scope invariants under -race
run_suite "tenant_isolation_race" \
	bash -c '
		set -euo pipefail
		go test -race -v -count=1 ./internal/driver/postgres -run "TestOrgIsolatesStores"
		go test -race -v -count=1 ./apps/event -run "TestPlaybackIsTheirsOnly|TestAnonError_RealOrgNeverTakesACallerChosenName"
		go test -race -v -count=1 ./apps/o11y -run "TestProductScopeStillRefusesWhatItAlwaysRefused|TestEveryRoutedAppHasAProductScope|TestTheFallbackDoesNotSwallowTheFleet|TestFoldedServicesAreProbedWhereCloudServesThem"
		go test -race -v -count=1 ./apps/commerce -run "TestAnOrgAloneReadsNothing"
	'

COMMIT_SHA="$(git rev-parse HEAD 2>/dev/null || echo unknown)"
RECEIPT_FILE="$TMPDIR_GATE/receipt.json"

set +e
python3 - "$SUITES_FILE" "$METRICS_FILE" "$COMMIT_SHA" "$RECEIPT_FILE" <<'PY'
import datetime, json, os, sys

suites_path, metrics_path, commit_sha, receipt_path = sys.argv[1:5]

BASELINES = {
    "idle_cpu_millicores":       {"max": 100.0, "unit": "m"},
    "idle_pg_conns":             {"max": 32.0,  "unit": "conns"},
    "full_tenant_polling_scans": {"max": 0.0,   "unit": "scans"},
    "local_health_p95_ms":       {"max": 10.0,  "unit": "ms"},
}

suites = []
with open(suites_path, "r", encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if line:
            suites.append(json.loads(line))

observed = {}
all_metrics = []
with open(metrics_path, "r", encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if not line:
            continue
        m = json.loads(line)
        all_metrics.append(m)
        name = m.get("metric")
        if name:
            observed[name] = m

thresholds = {}
breaches = []
for name, spec in BASELINES.items():
    max_val = spec["max"]
    unit = spec["unit"]
    if name not in observed:
        thresholds[name] = {
            "observed": None,
            "max": max_val,
            "unit": unit,
            "passed": False,
            "reason": "missing required metric",
        }
        breaches.append(f"{name}: missing required metric (budget <= {max_val}{unit})")
        continue
    val = float(observed[name]["value"])
    ok = val <= max_val
    thresholds[name] = {
        "observed": round(val, 4),
        "max": max_val,
        "unit": unit,
        "passed": ok,
    }
    if not ok:
        breaches.append(f"{name}: observed {val}{unit} exceeds budget <= {max_val}{unit}")

suites_passed = all(s["status"] == "pass" for s in suites) and len(suites) > 0
thresholds_passed = len(breaches) == 0
overall_passed = suites_passed and thresholds_passed

receipt = {
    "schema": "hanzo.perf-gate.v1",
    "generated_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "commit": commit_sha,
    "race_enabled": True,
    "passed": overall_passed,
    "suites": suites,
    "thresholds": thresholds,
    "metrics": all_metrics,
    "breaches": breaches,
}

with open(receipt_path, "w", encoding="utf-8") as out:
    json.dump(receipt, out, indent=2, sort_keys=True)
    out.write("\n")

summary_path = os.environ.get("GITHUB_STEP_SUMMARY", "")
if summary_path:
    with open(summary_path, "a", encoding="utf-8") as sf:
        sf.write("### Wave 4 Fleet Performance & Stability Gate\n\n")
        sf.write(f"- **Verdict:** {'PASS' if overall_passed else 'FAIL'} (`{commit_sha[:12]}`)\n\n")
        sf.write("| Metric | Observed | Budget | Status |\n|---|---:|---:|---|\n")
        for k, v in thresholds.items():
            obs = "MISSING" if v["observed"] is None else f"{v['observed']}{v['unit']}"
            sf.write(f"| `{k}` | {obs} | <= {v['max']}{v['unit']} | {'PASS' if v['passed'] else 'FAIL'} |\n")
        sf.write("\n| Suite | Status | Duration |\n|---|---|---:|\n")
        for s in suites:
            sf.write(f"| `{s['name']}` | {s['status'].upper()} | {s['duration_ms']}ms |\n")

sys.exit(0 if overall_passed else 1)
PY
VERDICT_RC=$?
set -e

if [ -n "$OUT_PATH" ]; then
	mkdir -p "$(dirname "$OUT_PATH")"
	cp "$RECEIPT_FILE" "$OUT_PATH"
fi

cat "$RECEIPT_FILE"
exit "$VERDICT_RC"
