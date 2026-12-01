#!/usr/bin/env bash
# Equivalence gate for the shared-builder prototype.
#
# A faster build that ships a different binary is a regression, not a win. This
# extracts the service binary from the Arm A (per-service builder) image and the
# Arm B (shared builder) image and compares what actually matters: the embedded
# Go module list, the build settings, and the size.
#
# Usage: CONTAINER_ENGINE=podman hack/perf-binary-equivalence.sh <service> <binary>
#   e.g. CONTAINER_ENGINE=/tmp/podman-iso hack/perf-binary-equivalence.sh frontend aro-hcp-frontend
set -uo pipefail

ENGINE="${CONTAINER_ENGINE:-podman}"
SVC="${1:?service name}"
BIN="${2:?binary name}"

pull_binary() {  # $1=image  $2=dest-dir
  local cid
  cid=$("$ENGINE" create "$1") || return 1
  "$ENGINE" cp "$cid:/$BIN" "$2/" || { "$ENGINE" rm "$cid" >/dev/null; return 1; }
  "$ENGINE" rm "$cid" >/dev/null
}

A=/tmp/eq-$SVC-A; B=/tmp/eq-$SVC-B
rm -rf "$A" "$B"; mkdir -p "$A" "$B"

pull_binary "localhost/arma-$SVC:test" "$A" || { echo "could not extract Arm A image"; exit 1; }
pull_binary "localhost/armb-$SVC:test" "$B" || { echo "could not extract Arm B image"; exit 1; }

echo "== $SVC =="
echo "  size   A=$(stat -c%s "$A/$BIN")  B=$(stat -c%s "$B/$BIN")"
echo "  sha256 A=$(sha256sum "$A/$BIN" | cut -c1-16)  B=$(sha256sum "$B/$BIN" | cut -c1-16)"

for what in dep build; do
  diff <(go version -m "$A/$BIN" | grep -E "^	$what" | sort) \
       <(go version -m "$B/$BIN" | grep -E "^	$what" | sort) > "/tmp/eq-$SVC-$what.diff"
  if [[ -s "/tmp/eq-$SVC-$what.diff" ]]; then
    echo "  $what: DIFFERS"
    sed 's/^/      /' "/tmp/eq-$SVC-$what.diff" | head -20
  else
    n=$(go version -m "$A/$BIN" | grep -cE "^	$what")
    echo "  $what: identical ($n entries)"
  fi
done
