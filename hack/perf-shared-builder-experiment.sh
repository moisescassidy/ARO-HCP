#!/usr/bin/env bash
# Measure how much Go compile work the ARO-HCP service images share.
#
# Today each service image has its own Dockerfile that does `COPY . .` over the
# whole workspace and compiles in its own builder stage, so every service pays
# the full cost of the shared dependency graph (internal/, arohcp-cosmos-client/,
# client-go, azure-sdk, ...).
#
# Arm A ("today"): every service compiled against a COLD build cache.
# Arm B ("shared builder"): the first service pays cold, the rest reuse the
#         cache a single shared builder stage would give them.
#
# The ratio between the arms is what transfers to CI; absolute seconds are
# specific to this machine.
#
# Usage: hack/perf-shared-builder-experiment.sh [results-file]
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${1:-/tmp/shared-builder-results.txt}"

# Match the Dockerfiles: vendored, no network, FIPS-capable cgo build.
export GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local
export CGO_ENABLED=1 GOFIPS140=latest
export GOWORK="$ROOT/go.work"

# service_dir:binary_name  (the in-repo services built by `make build-services`)
SERVICES=(
  "frontend:aro-hcp-frontend"
  "backend:aro-hcp-backend"
  "kube-applier:kube-applier"
  "fleet:fleet"
  "mgmt-agent:mgmt-agent"
  "sessiongate:sessiongate"
  "admin/server:aro-hcp-admin"
  "swift-recorder:swift-recorder"
  "tooling/aro-hcp-exporter:aro-hcp-exporter"
)

build_one() {  # $1 = service dir ; prints elapsed seconds
  local dir="$1" start end
  start=$(date +%s.%N)
  ( cd "$ROOT/$dir" && go build -o "/tmp/sbx-$(basename "$dir")" . ) >/dev/null 2>&1
  local rc=$?
  end=$(date +%s.%N)
  if [[ $rc -ne 0 ]]; then echo "FAILED"; return; fi
  echo "$end $start" | awk '{printf "%.1f", $1-$2}'
}

: > "$OUT"
echo "ARO-HCP shared-builder experiment  ($(date -u +%FT%TZ))" | tee -a "$OUT"
echo "host: $(nproc) cores, go $(go version | awk '{print $3}')" | tee -a "$OUT"
echo | tee -a "$OUT"

echo "== Arm A: cold cache per service (models today's 9 independent builds) ==" | tee -a "$OUT"
total_a=0
for entry in "${SERVICES[@]}"; do
  dir="${entry%%:*}"
  [[ -d "$ROOT/$dir" ]] || { echo "  skip $dir (missing)" | tee -a "$OUT"; continue; }
  go clean -cache >/dev/null 2>&1
  t=$(build_one "$dir")
  printf "  %-34s %8s s\n" "$dir" "$t" | tee -a "$OUT"
  [[ "$t" != "FAILED" ]] && total_a=$(echo "$total_a $t" | awk '{print $1+$2}')
done
echo "  ---- Arm A total: ${total_a} s" | tee -a "$OUT"
echo | tee -a "$OUT"

echo "== Arm B: one cold build, rest share the cache (shared builder stage) ==" | tee -a "$OUT"
go clean -cache >/dev/null 2>&1
total_b=0
first=1
for entry in "${SERVICES[@]}"; do
  dir="${entry%%:*}"
  [[ -d "$ROOT/$dir" ]] || continue
  t=$(build_one "$dir")
  tag=$([[ $first -eq 1 ]] && echo "(cold)" || echo "(shared)")
  printf "  %-34s %8s s  %s\n" "$dir" "$t" "$tag" | tee -a "$OUT"
  [[ "$t" != "FAILED" ]] && total_b=$(echo "$total_b $t" | awk '{print $1+$2}')
  first=0
done
echo "  ---- Arm B total: ${total_b} s" | tee -a "$OUT"
echo | tee -a "$OUT"

echo "$total_a $total_b" | awk '{
  printf "RESULT: Arm A %.1f s  ->  Arm B %.1f s   saved %.1f s (%.0f%%)\n", $1, $2, $1-$2, 100*($1-$2)/$1
}' | tee -a "$OUT"
echo "(results also written to $OUT)"
