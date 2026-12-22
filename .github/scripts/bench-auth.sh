#!/usr/bin/env bash
# Collect one sample from the current checkout. A passing package can have zero benchmarks.
set -euo pipefail
GOFLAGS=-race=false GOWORK=off GOMAXPROCS=1 go test ./plugins -run '^$' \
  -bench '^BenchmarkAuthenticateValidAccess$' -benchmem -benchtime=1s -count=1 |
  awk '
    { print }
    $1 ~ /^BenchmarkAuthenticateValidAccess(-[0-9]+)?$/ {
      rows++
      if ($1 == "BenchmarkAuthenticateValidAccess" && $2 ~ /^[1-9][0-9]*$/ && $3 ~ /^[0-9]+([.][0-9]+)?$/ && $3 > 0 && $4 == "ns/op") valid++
    }
    END { if (rows != 1 || valid != 1) exit 1 }
  '
