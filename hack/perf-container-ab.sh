#!/usr/bin/env bash
# Stage 3 of the container-technology test plan: a real podman A/B.
#
#   Arm A (today)  : four independent per-service builds, each COPY . . + own compile
#   Arm B (shared) : one shared builder image, then four trivial final-stage images
#
# Also checks artifact equivalence, which is the gate that actually matters:
# a faster build that ships a different binary is a regression.
#
# Usage: hack/perf-container-ab.sh [results-file]
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${1:-/tmp/container-ab-results.txt}"
ENGINE="${CONTAINER_ENGINE:-podman}"
LOGF="${OUT%.txt}.buildlog"
: > "$LOGF"
REV="$(cd "$ROOT" && git rev-parse HEAD)"

# service:dockerfile:binary
SERVICES=(
  "frontend:frontend/Dockerfile:aro-hcp-frontend"
  "backend:backend/Dockerfile:aro-hcp-backend"
  "kube-applier:kube-applier/Dockerfile:kube-applier"
  "fleet:fleet/Dockerfile:fleet"
)

say() { echo "$@" | tee -a "$OUT"; }

# elapsed <now> <start>
elapsed() { echo "$1 $2" | awk '{printf "%.1f", $1-$2}'; }

# Wipe every layer and build cache so the arm starts genuinely cold.
cold() { "$ENGINE" system prune -af >/dev/null 2>&1; "$ENGINE" builder prune -af >/dev/null 2>&1; }

extract() {  # $1=image  $2=path-in-image  $3=dest
  local cid
  cid=$("$ENGINE" create "$1" 2>/dev/null) || return 1
  "$ENGINE" cp "$cid:$2" "$3" >/dev/null 2>&1
  "$ENGINE" rm "$cid" >/dev/null 2>&1
}

: > "$OUT"
say "ARO-HCP container A/B  ($(date -u +%FT%TZ))"
say "engine: $("$ENGINE" --version)   host: $(nproc) cores   rev: ${REV:0:12}"
say ""

############################ Arm A ############################
say "== Arm A: four independent per-service builds (today) =="
say "   (cache cleared before EACH service — models one ephemeral CI pod per image)"
a_start=$(date +%s.%N)
for e in "${SERVICES[@]}"; do
  svc="${e%%:*}"; rest="${e#*:}"; df="${rest%%:*}"
  # Critical: the /go/cache mount is shared by target path across all builds on a
  # host, so without clearing it per service this measures the cache, not the
  # build topology. In CI each image is a separate pod and gets an empty mount.
  cold
  s=$(date +%s.%N)
  ( cd "$ROOT" && "$ENGINE" build . --file "$df" \
      --build-arg PLATFORM=linux/amd64 \
      --build-arg ARO_HCP_REVISION="$REV" \
      -t "arma-$svc:test" ) >>"$LOGF" 2>&1
  rc=$?
  t=$(elapsed "$(date +%s.%N)" "$s")
  say "$(printf '  %-16s %8s s  %s' "$svc" "$t" "$([ $rc -eq 0 ] && echo ok || echo FAILED)")"
done
a_total=$(elapsed "$(date +%s.%N)" "$a_start")
say "  ---- Arm A total: ${a_total} s"
say ""

############################ Arm B ############################
say "== Arm B: one shared builder, then four final-stage images =="
cold
b_start=$(date +%s.%N)
s=$(date +%s.%N)
( cd "$ROOT" && "$ENGINE" build . --file Containerfile.service-builder \
    --build-arg PLATFORM=linux/amd64 \
    --build-arg ARO_HCP_REVISION="$REV" \
    -t aro-hcp-service-builder:test ) >>"$LOGF" 2>&1
rc=$?
say "$(printf '  %-16s %8s s  %s' "shared-builder" "$(elapsed "$(date +%s.%N)" "$s")" "$([ $rc -eq 0 ] && echo ok || echo FAILED)")"

for e in "${SERVICES[@]}"; do
  svc="${e%%:*}"; bin="${e##*:}"
  s=$(date +%s.%N)
  printf 'FROM aro-hcp-service-builder:test AS b\nFROM mcr.microsoft.com/azurelinux/distroless/base:3.0\nUSER 65532:65532\nWORKDIR /\nCOPY --from=b /out/%s .\nENTRYPOINT ["/%s"]\n' "$bin" "$bin" \
    > "/tmp/Dockerfile.shared-$svc"
  ( cd "$ROOT" && "$ENGINE" build . --file "/tmp/Dockerfile.shared-$svc" -t "armb-$svc:test" ) >>"$LOGF" 2>&1
  rc=$?
  say "$(printf '  %-16s %8s s  %s' "$svc" "$(elapsed "$(date +%s.%N)" "$s")" "$([ $rc -eq 0 ] && echo ok || echo FAILED)")"
done
b_total=$(elapsed "$(date +%s.%N)" "$b_start")
say "  ---- Arm B total: ${b_total} s"
say ""

############################ Equivalence ############################
say "== Equivalence gate: is the shipped binary the same? =="
for e in "${SERVICES[@]}"; do
  svc="${e%%:*}"; bin="${e##*:}"
  rm -rf "/tmp/eqA-$svc" "/tmp/eqB-$svc"; mkdir -p "/tmp/eqA-$svc" "/tmp/eqB-$svc"
  extract "arma-$svc:test" "/$bin" "/tmp/eqA-$svc/" || { say "  $svc: could not extract Arm A"; continue; }
  extract "armb-$svc:test" "/$bin" "/tmp/eqB-$svc/" || { say "  $svc: could not extract Arm B"; continue; }
  ma=$(go version -m "/tmp/eqA-$svc/$bin" 2>/dev/null | grep -c '^	dep')
  mb=$(go version -m "/tmp/eqB-$svc/$bin" 2>/dev/null | grep -c '^	dep')
  sa=$(stat -c%s "/tmp/eqA-$svc/$bin" 2>/dev/null)
  sb=$(stat -c%s "/tmp/eqB-$svc/$bin" 2>/dev/null)
  if diff <(go version -m "/tmp/eqA-$svc/$bin" 2>/dev/null | grep '^	dep' | sort) \
           <(go version -m "/tmp/eqB-$svc/$bin" 2>/dev/null | grep '^	dep' | sort) >/dev/null; then
    verdict="MODULE LISTS MATCH"
  else
    verdict="*** MODULE LISTS DIFFER ***"
  fi
  say "$(printf '  %-16s deps A=%s B=%s   size A=%s B=%s   %s' "$svc" "$ma" "$mb" "$sa" "$sb" "$verdict")"
done
say ""

echo "$a_total $b_total" | awk '{
  if ($1>0) printf "RESULT: Arm A %.1f s  ->  Arm B %.1f s   saved %.1f s (%.0f%%)\n", $1,$2,$1-$2,100*($1-$2)/$1
}' | tee -a "$OUT"
say "(results also in $OUT)"
