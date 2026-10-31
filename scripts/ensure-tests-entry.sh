#!/usr/bin/env bash
# 为每个含测试的 Go 包补齐 tests_test.go。
#
# 用法：
#   scripts/ensure-tests-entry.sh          # 生成缺失的 tests_test.go
#   scripts/ensure-tests-entry.sh --check  # 只检查，有缺失时退出码 1
set -euo pipefail

cd "$(dirname "$0")/.."

check_only=0
if [ "${1:-}" = "--check" ]; then
  check_only=1
fi

missing=0
while IFS=$'\t' read -r dir name import_path; do
  # 没有 *_test.go 的包不受规则约束；通配无匹配时保留字面量，用 -e 判断。
  has_tests=0
  for f in "$dir"/*_test.go; do
    if [ -e "$f" ]; then
      has_tests=1
      break
    fi
  done
  [ "$has_tests" -eq 1 ] || continue

  entry="$dir/tests_test.go"
  [ -e "$entry" ] && continue

  if [ "$check_only" -eq 1 ]; then
    echo "missing: $import_path"
    missing=1
    continue
  fi

  printf 'package %s\n' "$name" > "$entry"
  echo "created: $import_path/tests_test.go"
done < <(go list -f '{{.Dir}}{{"\t"}}{{.Name}}{{"\t"}}{{.ImportPath}}' ./...)

if [ "$check_only" -eq 1 ] && [ "$missing" -eq 1 ]; then
  exit 1
fi
