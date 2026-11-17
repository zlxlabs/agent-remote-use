#!/bin/sh
set -eu

if [ "$#" -ne 0 ]; then
	printf '%s\n' 'usage: curl -fsSL <release>/install.sh | sh' >&2
	exit 2
fi

role=${ARU_ROLE-node}
case "$role" in
	node|control) ;;
	*) printf 'install-unsupported-role: %s\n' "$role" >&2; exit 2 ;;
esac

release_url=${ARU_RELEASE_URL:-https://github.com/zlxlabs/agent-remote-use/releases/latest/download}
release_url=${release_url%/}
install_dir=${ARU_INSTALL_DIR:-"$HOME/.local/bin"}
os=$(uname -s)
machine=$(uname -m)
case "$machine" in
	arm64|aarch64) arch=arm64 ;;
	x86_64|amd64) arch=amd64 ;;
	*) printf 'unsupported architecture: %s\n' "$machine" >&2; exit 1 ;;
esac
case "$os" in
	Darwin) release_os=darwin; checksum_command=shasum ;;
	Linux) release_os=linux; checksum_command=sha256sum ;;
	*) printf 'unsupported operating system: %s\n' "$os" >&2; exit 1 ;;
esac

if [ "$checksum_command" = shasum ]; then
	checksum() { shasum -a 256 "$1" | awk '{print $1}'; }
else
	checksum() { sha256sum "$1" | awk '{print $1}'; }
fi

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/aru-install.XXXXXX")
install_stage=
cleanup() {
	rm -rf "$tmp_dir"
	if [ -n "$install_stage" ]; then rm -rf "$install_stage"; fi
}
trap cleanup EXIT HUP INT TERM

curl -fsSL "$release_url/upstream.lock.json" -o "$tmp_dir/upstream.lock.json"
curl -fsSL "$release_url/SHA256SUMS" -o "$tmp_dir/SHA256SUMS"
platform="$release_os-$arch"
if [ "$release_os" = darwin ] && [ "$role" = node ]; then
	if entry=$(awk -v platform="$platform" '$0 ~ "^[[:space:]]*\"" platform "\"[[:space:]]*:" { print; count++ } END { if (count != 1) exit 1 }' "$tmp_dir/upstream.lock.json"); then
		:
	else
		printf 'invalid-upstream-lock-entry: %s\n' "$platform" >&2
		exit 1
	fi
	upstream_url=$(printf '%s\n' "$entry" | sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
	upstream_sha=$(printf '%s\n' "$entry" | sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
	upstream_archive=$(printf '%s\n' "$entry" | sed -n 's/.*"archive"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
	upstream_binary=$(printf '%s\n' "$entry" | sed -n 's/.*"binary"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
	[ -n "$upstream_url" ] && [ -n "$upstream_sha" ] && [ -n "$upstream_archive" ] && [ -n "$upstream_binary" ] || {
		printf '%s\n' 'invalid upstream.lock.json platform entry' >&2
		exit 1
	}
	[ "$upstream_archive" = tar.gz ] || { printf '%s\n' 'unsupported upstream archive format' >&2; exit 1; }
fi

aru_asset=$(awk -v os="$release_os" -v arch="$arch" '$2 ~ ("^aru_[^/]+_" os "_" arch "$" ) { print $2; count++ } END { if (count != 1) exit 1 }' "$tmp_dir/SHA256SUMS") || {
	printf '%s\n' 'release SHA256SUMS has no unique aru binary for this platform' >&2
	exit 1
}
curl -fsSL "$release_url/$aru_asset" -o "$tmp_dir/$aru_asset"

expected=$(awk -v name="$aru_asset" '$2 == name { print $1; count++ } END { if (count != 1) exit 1 }' "$tmp_dir/SHA256SUMS") || {
	printf 'install-checksum-mismatch: %s missing or duplicated in SHA256SUMS\n' "$aru_asset" >&2
	exit 1
}
actual=$(checksum "$tmp_dir/$aru_asset")
[ "$actual" = "$expected" ] || {
	printf 'install-checksum-mismatch: %s\n' "$aru_asset" >&2
	exit 1
}

if [ "$release_os" = darwin ] && [ "$role" = node ]; then
	curl -fsSL "$upstream_url" -o "$tmp_dir/agent-desktop.tar.gz"
	actual=$(checksum "$tmp_dir/agent-desktop.tar.gz")
	[ "$actual" = "$upstream_sha" ] || {
		printf 'install-checksum-mismatch: agent-desktop %s\n' "$platform" >&2
		exit 1
	}
	mkdir "$tmp_dir/desktop"
	tar -xzf "$tmp_dir/agent-desktop.tar.gz" -C "$tmp_dir/desktop"
	[ -f "$tmp_dir/desktop/$upstream_binary" ] || {
		printf 'locked agent-desktop archive is missing %s\n' "$upstream_binary" >&2
		exit 1
	}
	curl -fsSL "$release_url/aru-signing.zsh" -o "$tmp_dir/aru-signing.zsh"
fi

if [ "$release_os" = darwin ] && [ "$role" = node ]; then
	# Mac 首装自动签名 setup（U1）：以 aru-signing.zsh 自身的判据（keychain.pass
	# 与 signing.keychain-db 存在）判断是否已 setup；未 setup 时先跑一次 setup
	#（弹一次系统确认框），setup 失败则整体失败且不动已有安装。
	if [ ! -f "$HOME/.aru-signing/keychain.pass" ] || [ ! -f "$HOME/.aru-signing/signing.keychain-db" ]; then
		printf '%s\n' 'Setting up local code signing (a system confirm dialog will appear to trust the self-signed certificate).'
		zsh "$tmp_dir/aru-signing.zsh" setup || {
			printf '%s\n' 'install-signing-setup-failed: signing setup failed; existing installation left unchanged' >&2
			exit 1
		}
	fi
fi

mkdir -p "$install_dir"
install_stage="$install_dir/.aru-install.$$"
mkdir "$install_stage"
if [ "$release_os" = darwin ] && [ "$role" = node ]; then
	zsh "$tmp_dir/aru-signing.zsh" install "$tmp_dir/$aru_asset" "$tmp_dir/desktop/$upstream_binary"
	cp "$HOME/.aru-signing/bin/aru-node" "$install_stage/aru"
	cp "$HOME/.aru-signing/bin/agent-desktop" "$install_stage/agent-desktop"
else
	cp "$tmp_dir/$aru_asset" "$install_stage/aru"
fi
chmod 0755 "$install_stage/aru"
if [ "$release_os" = darwin ] && [ "$role" = node ]; then chmod 0755 "$install_stage/agent-desktop"; fi
mv -f "$install_stage/aru" "$install_dir/aru"
if [ "$release_os" = darwin ] && [ "$role" = node ]; then mv -f "$install_stage/agent-desktop" "$install_dir/agent-desktop"; fi
if [ "$role" = control ]; then
	printf '%s\n' 'Next step: aru up --install'
else
	printf '%s\n' 'Next step: aru join'
fi
