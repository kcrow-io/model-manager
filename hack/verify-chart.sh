#!/usr/bin/env bash
set -euo pipefail
VERIFY_CHART=1 "${GO:-go}" test -mod=readonly ./hack -run TestChart -count=1 -v
