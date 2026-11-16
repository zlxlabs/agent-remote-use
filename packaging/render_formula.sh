#!/bin/sh
set -eu

if [ "$#" -ne 2 ]; then
	printf 'usage: %s <version> <SHA256SUMS>\n' "$0" >&2
	exit 2
fi
version=$1
sums=$2
case "$version" in
	''|*[!0-9A-Za-z.+-]*) printf 'invalid version: %s\n' "$version" >&2; exit 1 ;;
esac
case "$version" in
	[0-9]*) ;;
	*) printf 'invalid version: %s\n' "$version" >&2; exit 1 ;;
esac

get_hash() {
	awk -v name="$1" '$2 == name { print $1; count++ } END { if (count != 1) exit 1 }' "$sums"
}
arm64=$(get_hash "aru_${version}_darwin_arm64") || {
	printf '%s\n' 'missing or duplicated darwin arm64 checksum' >&2
	exit 1
}
amd64=$(get_hash "aru_${version}_darwin_amd64") || {
	printf '%s\n' 'missing or duplicated darwin amd64 checksum' >&2
	exit 1
}
case "$arm64$amd64" in
	*[!0-9a-f]*|'') printf '%s\n' 'invalid SHA256SUMS checksum' >&2; exit 1 ;;
esac
[ "${#arm64}" -eq 64 ] && [ "${#amd64}" -eq 64 ] || {
	printf '%s\n' 'invalid SHA256SUMS checksum length' >&2
	exit 1
}

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
sed \
	-e "s/@VERSION@/$version/g" \
	-e "s/@DARWIN_ARM64_SHA256@/$arm64/g" \
	-e "s/@DARWIN_AMD64_SHA256@/$amd64/g" \
	"$root/packaging/homebrew/aru.rb.tmpl"
