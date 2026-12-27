#!/usr/bin/env bash
# 数据面性能护栏基准（人工复核，不设跨机器硬阈值）。
#
# 用法：scripts/bench.sh [benchtime]，默认 300ms。
#
# 复核口径（详见实施摘要 fixes/wb-data-month.md）：
#   - 不设跨机器阈值：本机 go1.27.5 与生产 Dockerfile go1.26.10 的 encoding/json
#     实现不同，ns/op、B/op 只做「同机、同命令、改前 vs 改后」对比；
#   - 重点看 allocs/op 与 B/op 是否回潮（新增一次整树解析通常 +2000 allocs / +0.5MB）；
#   - 关键行参考（M4 / go1.27.5 / -benchtime 500ms，一月后）：
#       ChatPrepModes/passthrough 2.04ms / 3.29MB / 5196 allocs（基线 2.41ms / 4.12MB / 5212）
#       ChatPrepModes/custom      2.25ms / 2.92MB / 5194 allocs（基线 2.43ms / 3.76MB / 5222）
#       ChatPrepModes/append      2.15ms / 3.29MB / 5201 allocs（基线 2.43ms / 4.14MB / 5217）
#       ChatStream2000Frames      6.98ms / 7.94MB / 86023 allocs（基线 8.25ms / 9.63MB / 122074）
#       TurnKeyLarge ~134µs / 5 allocs；DeriveCacheKeyLarge ~134µs / 6 allocs
#       ScanAll300K ~311µs vs IndividualScans300K ~337µs
#   - 不接入 CI 硬门禁；如需流水线提示，只做 allocs/op 人工复核标记/前后对比注释。
set -euo pipefail
cd "$(dirname "$0")/.."
BENCHTIME="${1:-300ms}"
PKGS="./internal/server/ ./internal/upstream/ ./internal/session/ ./internal/jsonscan/"
PATTERN='BenchmarkChatPrepModes|BenchmarkChatPrep$|BenchmarkChatStream2000Frames|BenchmarkArchiveContext|BenchmarkTurnKeyLarge|BenchmarkDeriveCacheKeyLarge|BenchmarkExtractKeyExplicitLarge|BenchmarkPrepareBodyAgentic$|BenchmarkPrepareBodyAgenticNoSanitize|BenchmarkHasFingerprintClean300K|BenchmarkStrictShapesEntries|BenchmarkScanAll300K|BenchmarkIndividualScans300K'
exec go test -run '^$' -bench "$PATTERN" -benchmem -benchtime "$BENCHTIME" $PKGS
