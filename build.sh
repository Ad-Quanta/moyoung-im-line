#!/bin/sh
set -eu
CGO_ENABLED=0 exec go build -o line-inbox "$@" ./cmd/line-inbox
