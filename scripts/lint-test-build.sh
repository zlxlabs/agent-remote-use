#!/usr/bin/env bash
# 锁死测试内 go build：只允许每包构建 aru 本体的一处，以及 cmd/aru/version_test.go
# 的 -ldflags 注入构建；每处都必须带 buildvcs=false。
set -euo pipefail
cd "$(dirname "$0")/.."

whitelist='
cmd/aru/e2e_test.go
cmd/aru/version_test.go
gateway/routes_tools_per_device_test.go
'

fail=0
while IFS= read -r line; do
	[ -n "$line" ] || continue
	file=${line%%:*}
	file=${file#./}
	rest=${line#*:}
	lineno=${rest%%:*}
	allowed=0
	while IFS= read -r w; do
		[ -n "$w" ] || continue
		if [ "$file" = "$w" ]; then
			allowed=1
			break
		fi
	done <<EOF
$whitelist
EOF
	if [ "$allowed" -eq 0 ]; then
		echo "lint-test-build: $file:$lineno: \"go\", \"build\" is not on the aru-binary whitelist" >&2
		fail=1
		continue
	fi
	window=$(sed -n "${lineno},$((lineno + 15))p" "$file")
	if ! printf '%s\n' "$window" | grep -q 'buildvcs=false'; then
		echo "lint-test-build: $file:$lineno: \"go\", \"build\" missing buildvcs=false in the same call" >&2
		fail=1
	fi
done < <(grep -nR --include='*_test.go' '"go", "build"' . || true)

if [ "$fail" -ne 0 ]; then
	exit 1
fi
echo "lint-test-build: ok"
