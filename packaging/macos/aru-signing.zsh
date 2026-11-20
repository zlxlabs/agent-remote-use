#!/bin/zsh
# Fixed local code signing for aru-node and agent-desktop.
# Private key lives only in signing.keychain-db; disk does not keep key or p12.
set -euo pipefail
setopt POSIX_TRAPS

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
typeset KEYCHAIN_WORK_ACTIVE=0 CLEANUP_SETUP_FILES=0

# Reads `security list-keychains -d user` lines from stdin; prints one path per line.
parse_keychain_list() {
	local line kc
	while IFS= read -r line; do
		[[ -z $line ]] && continue
		kc=$(printf '%s\n' "$line" | sed -E 's/^[[:space:]]*"(.*)"[[:space:]]*$/\1/')
		print -r -- "$kc"
	done
}

capture_keychains() {
	ORIG_KEYCHAINS=()
	local kc
	while IFS= read -r kc; do
		[[ -n $kc ]] && ORIG_KEYCHAINS+=("$kc")
	done < <(security list-keychains -d user | parse_keychain_list)
	if (( ${#ORIG_KEYCHAINS} == 0 )); then
		print -u2 "error: keychain search list is empty"
		exit 1
	fi
	local p
	for p in "${ORIG_KEYCHAINS[@]}"; do
		if [[ ! -f $p ]]; then
			print -u2 "error: keychain path is not an existing file: $p"
			exit 1
		fi
	done
}

restore_keychains() {
	if (( ${#ORIG_KEYCHAINS} == 0 )); then
		print -u2 "error: original keychain search list is empty, refusing to restore"
		security lock-keychain "$KEYCHAIN" 2>/dev/null || true
		return 1
	fi
	security list-keychains -d user -s "${ORIG_KEYCHAINS[@]}" || {
		print -u2 "error: failed to restore original user keychain search list"
		return 1
	}
	security lock-keychain "$KEYCHAIN" 2>/dev/null || true
}

cleanup_keychain_work() {
	local result=$?
	trap - EXIT
	if (( KEYCHAIN_WORK_ACTIVE )); then
		restore_keychains || result=$?
		if (( CLEANUP_SETUP_FILES )); then
			rm -f "${SIGN_DIR}/key.pem" "${SIGN_DIR}/signing.p12" "${SIGN_DIR}/openssl.cnf" || result=$?
		fi
	fi
	exit "$result"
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
	local out
	out=$(security find-identity -p codesigning -v "$KEYCHAIN" 2>&1) || return 1
	# macOS 27 prints "N valid identities found" even when Key Usage is wrong;
	# codesign then fails with "no identity found". Treat that as not ready.
	if grep -Eqi 'Invalid Key Usage' <<<"$out"; then
		return 1
	fi
	if ! grep -Eq '[1-9][0-9]* valid identities found' <<<"$out"; then
		return 1
	fi
	return 0
}

identity_probe() {
	local identity=$1
	(
		local probe_dir
		probe_dir=$(mktemp -d) || exit 1
		trap 'rm -rf "$probe_dir"' EXIT
		cp /usr/bin/true "$probe_dir/probe" || exit 1
		codesign --force --sign "$identity" --keychain "$KEYCHAIN" "$probe_dir/probe" || exit 1
		codesign --verify "$probe_dir/probe"
	)
}

report_identity_probe_failure() {
	print -u2 "error: signing identity unusable: codesign probe failed"
	print -u2 "check that this desktop session can access and use the signing identity; the probe ran with $KEYCHAIN temporarily in the user search list"
	print -u2 "keep the existing signing certificate and keychain; do not delete or replace an identity that may still be usable"
}

# Existing cert.pem must carry CA:FALSE + digitalSignature. Missing either
# makes codesign report "no identity found" on macOS 27.
cert_has_code_signing_extensions() {
	# Not `path`: zsh ties lowercase path to PATH; localizing it would leave
	# grep and every other external command missing inside this function.
	local cert_path=${1:-$CERT}
	[[ -f $cert_path ]] || return 1
	local text
	text=$(/usr/bin/openssl x509 -in "$cert_path" -noout -text 2>/dev/null) || return 1
	grep -Eqi 'CA:[[:space:]]*FALSE' <<<"$text" || return 1
	grep -Eqi 'Digital Signature' <<<"$text" || return 1
	return 0
}

report_existing_cert_missing_extensions() {
	printf '%s\n' "error: existing certificate $CERT is missing basicConstraints=CA:FALSE or keyUsage=digitalSignature; codesign will report no identity found." >&2
	printf '%s\n' "fix: delete $SIGN_DIR then re-run: zsh aru-signing.zsh setup" >&2
	printf '%s\n' "after recreating the identity, re-run install and re-grant Accessibility and Screen Recording; TCC follows the signing identity." >&2
}

cmd_setup() {
	mkdir -p -m 0700 "$SIGN_DIR"
	if [[ -f $CERT ]] && ! cert_has_code_signing_extensions; then
		report_existing_cert_missing_extensions
		exit 1
	fi
	capture_keychains
	KEYCHAIN_WORK_ACTIVE=1
	CLEANUP_SETUP_FILES=1
	if [[ ! -f $CERT || ! -f $KEYCHAIN || ! -f $PASSFILE ]]; then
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
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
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
	fi
	security list-keychains -d user -s "$KEYCHAIN" "${ORIG_KEYCHAINS[@]}"
	if ! identity_valid; then
		local manager
		if [[ -n ${SSH_CONNECTION:-} || -n ${SSH_TTY:-} ]]; then
			print -u2 "error: setup needs the desktop session (not SSH); run it from Terminal on the Mac"
			exit 1
		fi
		manager=$(launchctl managername)
		if [[ $manager != Aqua ]]; then
			print -u2 "error: setup needs the desktop session (not SSH); run it from Terminal on the Mac"
			exit 1
		fi
		security add-trusted-cert -r trustRoot -p codeSign "$CERT"
	fi
	local hash
	hash=$(identity_hash)
	if ! identity_probe "$hash"; then
		report_identity_probe_failure
		exit 1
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
	KEYCHAIN_WORK_ACTIVE=1
	security unlock-keychain -p "$(<"$PASSFILE")" "$KEYCHAIN"
	security list-keychains -d user -s "$KEYCHAIN" "${ORIG_KEYCHAINS[@]}"
	hash=$(identity_hash)
	if ! identity_probe "$hash"; then
		report_identity_probe_failure
		exit 1
	fi
	cp "$aru_src" "${BIN_DIR}/aru-node.new"
	cp "$desktop_src" "${BIN_DIR}/agent-desktop.new"
	chmod 0755 "${BIN_DIR}/aru-node.new" "${BIN_DIR}/agent-desktop.new"
	codesign --force --sign "$hash" --keychain "$KEYCHAIN" --identifier "$ARU_ID" --timestamp=none "${BIN_DIR}/aru-node.new"
	codesign --force --sign "$hash" --keychain "$KEYCHAIN" --identifier "$DESKTOP_ID" --timestamp=none "${BIN_DIR}/agent-desktop.new"
	mv "${BIN_DIR}/aru-node.new" "${BIN_DIR}/aru-node"
	mv "${BIN_DIR}/agent-desktop.new" "${BIN_DIR}/agent-desktop"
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
	local i=0 last_line="" exit_code=""
	while (( i < 120 )); do
		last_line=$(launchctl print "${gui}/${GRANT_LABEL}" 2>/dev/null | sed -n 's/^[[:space:]]*last exit code = //p' | tail -n 1 || true)
		if [[ -n $last_line && $last_line != '(never exited)' ]]; then
			exit_code=${last_line%%[^0-9]*}
			break
		fi
		sleep 0.25
		i=$((i + 1))
	done
	if [[ -z $exit_code ]]; then
		print -u2 "error: grant LaunchAgent did not finish within 30s"
		launchctl bootout "${gui}/${GRANT_LABEL}" 2>/dev/null || true
		rm -f "$plist"
		if [[ -s $err ]]; then
			cat "$err" >&2
		fi
		exit 1
	fi
	launchctl bootout "${gui}/${GRANT_LABEL}" 2>/dev/null || true
	rm -f "$plist"
	if [[ -s $out ]]; then
		cat "$out"
	fi
	if [[ $exit_code != 0 && -s $err ]]; then
		cat "$err" >&2
	fi
	return "$exit_code"
}

if [[ ${ZSH_EVAL_CONTEXT} == toplevel ]]; then
	trap cleanup_keychain_work EXIT
	(( $# >= 1 )) || usage
	case $1 in
		setup) shift; cmd_setup "$@" ;;
		install) shift; cmd_install "$@" ;;
		request) shift; cmd_request "$@" ;;
		*) usage ;;
	esac
fi
