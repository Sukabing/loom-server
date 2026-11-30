#!/usr/bin/env bash
# 在测试临时目录中验证 Loom 服务端。
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
go test -count=1 ./...
