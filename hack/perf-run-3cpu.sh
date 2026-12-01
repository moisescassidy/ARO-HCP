#!/usr/bin/env bash
# Run the shared-builder compile A/B pinned to 3 CPUs, matching the CPU request
# that OpenShift CI gives every ARO-HCP image build pod
# (`resources: '*': requests: cpu "3"` in the ci-operator config).
#
# The 16-core numbers in the main experiment show the ratio; this one produces
# the absolute seconds the CI cost model needs.
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
exec taskset -c 0-2 ./hack/perf-shared-builder-experiment.sh "${1:-/tmp/sbx-3cpu.txt}"
