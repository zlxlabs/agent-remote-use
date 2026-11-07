#!/bin/zsh
# Fixed local code signing for aru-node and agent-desktop.
# Private key lives only in signing.keychain-db; disk does not keep key or p12.
set -euo pipefail

SIGN_DIR="${HOME}/.aru-signing"
CERT="${SIGN_DIR}/cert.pem"
KEYCHAIN="${SIGN_DIR}/signing.keychain-db"
PASSFILE="${SIGN_DIR}/keychain.pass"
BIN_DIR="${SIGN_DIR}/bin"
CN="aru local code signing"
ARU_ID="com.zlxlabs.aru"
DESKTOP_ID="com.zlxlabs.aru.agent-desktop"
GRANT_LABEL="com.zlxlabs.aru-node-grant"

usage() {
	print -u2 "usage: $0 setup | install <aru> <agent-desktop> | request [node-plist]"
	exit 2
}

xml_escape() {
	local s=$1
	s=${s//&/&amp;}
	s=${s//</&lt;}
	s=${s//>/&gt;}
	s=${s//\"/&quot;}
	print -r -- "$s"
}

resolve_real() {
	local p=$1
	if [[ ! -e $p ]]; then
		print -u2 "error: $p not found"
		exit 1
	fi
	while [[ -L $p ]]; do
		local target
		target=$(readlink "$p")
		if [[ $target != /* ]]; then
			p="$(cd -P "$(dirname "$p")" && pwd)/$target"
		else
			p=$target
		fi
	done
	local dir
	dir=$(cd -P "$(dirname "$p")" && pwd)
	print -r -- "$dir/$(basename "$p")"
}

typeset -a ORIG_KEYCHAINS

capture_keychains() {
	ORIG_KEYCHAINS=()
	local line
	while IFS= read -r line; do
		line=${${line##[[:space:]]#}%%[[:space:]]#}
		line=${line#\"}
		line=${line%\"}
		[[ -n $line ]] && ORIG_KEYCHAINS+=("$line")
	done < <(security list-keychains -d user)
}

restore_keychains() {
	if (( ${#ORIG_KEYCHAINS} )); then
		security list-keychains -d user -s "${ORIG_KEYCHAINS[@]}"
	fi
	security lock-keychain "$KEYCHAIN" 2>/dev/null || true
}

identity_hash() {
	security unlock-keychain -p "$(<"$PASSFILE")" "$KEYCHAIN" >/dev/null
	local line
	line=$(security find-identity -p codesigning -v "$KEYCHAIN" | awk '/aru local code signing/ {print $2; exit}')
	if [[ -z $line ]]; then
		print -u2 "error: no codesigning identity in $KEYCHAIN"
		exit 1
	fi
	print -r -- "$line"
}

identity_valid() {
	[[ -f $KEYCHAIN ]] || return 1
	security find-identity -p codesigning -v "$KEYCHAIN" | grep -Eq '[1-9][0-9]* valid identities found' || return 1
	return 0
}

cmd_setup() {
	mkdir -p -m 0700 "$SIGN_DIR"
	if [[ ! -f $CERT || ! -f $KEYCHAIN || ! -f $PASSFILE ]]; then
		capture_keychains
		trap restore_keychains EXIT
		/usr/bin/openssl rand -hex 16 | tr -d '\n' > "$PASSFILE"
		chmod 0600 "$PASSFILE"
		local pass key p12 cnf
		pass=$(<"$PASSFILE")
		key="${SIGN_DIR}/key.pem"
		p12="${SIGN_DIR}/signing.p12"
		cnf="${SIGN_DIR}/openssl.cnf"
		cat > "$cnf" <<'EOF'
[req]
default_bits = 2048
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = aru local code signing
[ext]
extendedKeyUsage=critical,codeSigning
EOF
		/usr/bin/openssl req -new -x509 -days 3650 -nodes -config "$cnf" -keyout "$key" -out "$CERT"
		/usr/bin/openssl pkcs12 -export -inkey "$key" -in "$CERT" -name "$CN" -out "$p12" -passout "file:$PASSFILE"
		rm -f "$KEYCHAIN"
		security create-keychain -p "$pass" "$KEYCHAIN"
		security set-keychain-settings "$KEYCHAIN"
		security unlock-keychain -p "$pass" "$KEYCHAIN"
		security import "$p12" -k "$KEYCHAIN" -P "$pass" -T /usr/bin/codesign -T /usr/bin/security
		security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$pass" "$KEYCHAIN"
		rm -f "$key" "$p12" "$cnf"
		restore_keychains
		trap - EXIT
	fi
	if ! identity_valid; then
		security add-trusted-cert -r trustRoot -p codeSign "$CERT"
	fi
}

cmd_install() {
	(( $# == 2 )) || usage
	local aru_src desktop_src hash
	aru_src=$(resolve_real "$1")
	desktop_src=$(resolve_real "$2")
	[[ -f $aru_src && -f $desktop_src ]] || { print -u2 "error: both inputs must be files"; exit 1 }
	[[ -f $PASSFILE && -f $KEYCHAIN ]] || { print -u2 "error: run setup first"; exit 1 }
	mkdir -p "$BIN_DIR"
	capture_keychains
	trap restore_keychains EXIT
	security unlock-keychain -p "$(<"$PASSFILE")" "$KEYCHAIN"
	security list-keychains -d user -s "$KEYCHAIN" "${ORIG_KEYCHAINS[@]}"
	hash=$(identity_hash)
	cp "$aru_src" "${BIN_DIR}/aru-node.new"
	cp "$desktop_src" "${BIN_DIR}/agent-desktop.new"
	chmod 0755 "${BIN_DIR}/aru-node.new" "${BIN_DIR}/agent-desktop.new"
	codesign --force --sign "$hash" --identifier "$ARU_ID" --timestamp=none "${BIN_DIR}/aru-node.new"
	codesign --force --sign "$hash" --identifier "$DESKTOP_ID" --timestamp=none "${BIN_DIR}/agent-desktop.new"
	mv "${BIN_DIR}/aru-node.new" "${BIN_DIR}/aru-node"
	mv "${BIN_DIR}/agent-desktop.new" "${BIN_DIR}/agent-desktop"
	restore_keychains
	trap - EXIT
}

cmd_request() {
	local node_plist="${1:-$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist}"
	if [[ -z ${ARU_BIN:-} || -z ${ARU_DATA_DIR:-} ]]; then
		if [[ -f $node_plist ]]; then
			ARU_BIN=$(/usr/libexec/PlistBuddy -c 'Print :EnvironmentVariables:ARU_BIN' "$node_plist")
			ARU_DATA_DIR=$(/usr/libexec/PlistBuddy -c 'Print :EnvironmentVariables:ARU_DATA_DIR' "$node_plist")
		fi
	fi
	: "${ARU_BIN:?ARU_BIN is the signed aru-node}"
	: "${ARU_DATA_DIR:?ARU_DATA_DIR is the node data directory}"
	print "Grant via one-shot LaunchAgent so TCC responsible is aru-node, not the terminal."
	print "First run prompts Accessibility; second run prompts Screen Recording."
	print "Authorize in System Settings, then run request again."
	local gui plist out err
	gui="gui/$(id -u)"
	plist="${SIGN_DIR}/grant.plist"
	out="${SIGN_DIR}/grant.out"
	err="${SIGN_DIR}/grant.err"
	mkdir -p -m 0700 "$SIGN_DIR"
	: > "$out"
	: > "$err"
	cat > "$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>${GRANT_LABEL}</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/zsh</string>
		<string>-c</string>
		<string>exec "\$ARU_BIN" node request-permissions --data-dir "\$ARU_DATA_DIR"</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>ARU_BIN</key>
		<string>$(xml_escape "$ARU_BIN")</string>
		<key>ARU_DATA_DIR</key>
		<string>$(xml_escape "$ARU_DATA_DIR")</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<false/>
	<key>StandardOutPath</key>
	<string>$(xml_escape "$out")</string>
	<key>StandardErrorPath</key>
	<string>$(xml_escape "$err")</string>
</dict>
</plist>
EOF
	launchctl bootout "${gui}/${GRANT_LABEL}" 2>/dev/null || true
	launchctl bootstrap "$gui" "$plist"
	local i=0
	while (( i < 120 )); do
		if launchctl print "${gui}/${GRANT_LABEL}" 2>/dev/null | grep -q 'state = running'; then
			sleep 0.25
			i=$((i + 1))
			continue
		fi
		break
	done
	launchctl bootout "${gui}/${GRANT_LABEL}" 2>/dev/null || true
	rm -f "$plist"
	[[ -s $out ]] && cat "$out"
	[[ -s $err ]] && cat "$err" >&2
}

(( $# >= 1 )) || usage
case $1 in
	setup) shift; cmd_setup "$@" ;;
	install) shift; cmd_install "$@" ;;
	request) shift; cmd_request "$@" ;;
	*) usage ;;
esac
