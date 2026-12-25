#!/usr/bin/env bash
# 比较基线版本与当前工作区的导出 API，根模块出现不兼容变更即失败。
# 用法：scripts/check_api_compat.sh [BASE_REF]，BASE_REF 默认为最近的 tag；仓库还没有 tag 时跳过。
# ALLOW_BREAKING=1 时只报告不失败（用于已在 CHANGELOG 声明破坏性变更的 PR）。
# 只检查根模块的导出包；internal 包与 integration/postgres 独立模块不在范围内。
set -euo pipefail
cd "$(dirname "$0")/.."

APIDIFF="golang.org/x/exp/cmd/apidiff@v0.0.0-20261014143641-f0251eb4aa3e"
MODULE="$(go list -m)"

if [ $# -ge 1 ]; then
  BASE="$1"
elif ! BASE="$(git describe --tags --abbrev=0 2>/dev/null)"; then
  echo "仓库还没有 tag，没有可比较的基线，跳过兼容检查。"
  exit 0
fi

work="$(mktemp -d)"
trap 'git worktree remove --force "$work/base" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

git worktree add --quiet --detach "$work/base" "$BASE"
(cd "$work/base" && go run "$APIDIFF" -m -w "$work/base.exp" "$MODULE")
go run "$APIDIFF" -m -w "$work/head.exp" "$MODULE"
go run "$APIDIFF" -m -incompatible "$work/base.exp" "$work/head.exp" >"$work/diff.txt"

if ! grep -q '^- ' "$work/diff.txt"; then
  echo "相对 $BASE 无不兼容 API 变更。"
  exit 0
fi
echo "相对 $BASE 的不兼容 API 变更："
cat "$work/diff.txt"
if [ "${ALLOW_BREAKING:-0}" = "1" ]; then
  echo "ALLOW_BREAKING=1：已声明破坏性变更，仅报告。"
  exit 0
fi
echo "出现不兼容 API 变更：请在 CHANGELOG 的“未发布”中以“**破坏性**”标注并写迁移说明，再以 ALLOW_BREAKING=1 放行。" >&2
exit 1
