#!/bin/bash
set -euo pipefail
CGO_ENABLED=0 go build -o line-inbox.exe "$@" ./cmd/line-inbox
