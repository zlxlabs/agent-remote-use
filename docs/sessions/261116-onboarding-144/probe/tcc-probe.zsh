#!/bin/zsh
# Mac TCC probe for #144 M0-P1. Aqua login session only; SSH results do not count.
# Paths and identities come from env; nothing host-specific is baked in.
set -euo pipefail

ARU_BUNDLE_ID=${ARU_BUNDLE_ID:-com.zlxlabs.aru}
DESKTOP_BUNDLE_ID=${DESKTOP_BUNDLE_ID:-com.zlxlabs.aru.agent-desktop}
PROBE_DIR=${ARU_PROBE_DIR:-${TMPDIR:-/tmp}/aru-tcc-probe}
PROBE_LABEL=${PROBE_LABEL:-com.zlxlabs.aru-tcc-probe}
ARU_BIN=${ARU_BIN:-}
DESKTOP_BIN=${DESKTOP_BIN:-}
RELEASE_URL=${RELEASE_URL:-}

usage() {
	print -u2 "usage: $0 reset|check|quarantine"
	print -u2 "env: ARU_BIN DESKTOP_BIN ARU_PROBE_DIR ARU_BUNDLE_ID DESKTOP_BUNDLE_ID RELEASE_URL"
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

require_darwin() {
	[[ $(uname -s) == Darwin ]] || {
		print -u2 "error: $1 must run on macOS in an Aqua login session"
		exit 1
	}
}

require_file() {
	[[ -n ${1:-} && -f $1 ]] || {
		print -u2 "error: missing file: ${1:-unset}"
		exit 1
	}
}

codesign_id() {
	codesign --display --verbose=2 "$1" 2>&1 | sed -n 's/^Identifier=//p' | head -n 1
}

# One-shot LaunchAgent whose process is argv[1] itself (not a shell),
# so TCC responsible is aru-node or agent-desktop.
run_launchagent_exec() {
	local out=$1 err=$2
	shift 2
	(( $# >= 1 )) || {
		print -u2 "error: run_launchagent_exec needs a program"
		exit 1
	}
	local gui="gui/$(id -u)" plist="${PROBE_DIR}/probe.plist" i=0 last_line="" exit_code=""
	mkdir -p -m 0700 "$PROBE_DIR"
	: > "$out"
	: > "$err"
	{
		print '<?xml version="1.0" encoding="UTF-8"?>'
		print '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">'
		print '<plist version="1.0"><dict>'
		print "	<key>Label</key><string>$(xml_escape "$PROBE_LABEL")</string>"
		print '	<key>ProgramArguments</key><array>'
		local a
		for a in "$@"; do
			print "		<string>$(xml_escape "$a")</string>"
		done
		print '	</array><key>EnvironmentVariables</key><dict>'
		print "		<key>HOME</key><string>$(xml_escape "$HOME")</string>"
		print "		<key>PATH</key><string>$(xml_escape "$PATH")</string>"
		[[ -n ${ARU_DATA_DIR:-} ]] && print "		<key>ARU_DATA_DIR</key><string>$(xml_escape "$ARU_DATA_DIR")</string>"
		print '	</dict><key>RunAtLoad</key><true/><key>KeepAlive</key><false/>'
		print "	<key>StandardOutPath</key><string>$(xml_escape "$out")</string>"
		print "	<key>StandardErrorPath</key><string>$(xml_escape "$err")</string>"
		print '</dict></plist>'
	} > "$plist"
	launchctl bootout "${gui}/${PROBE_LABEL}" 2>/dev/null || true
	launchctl bootstrap "$gui" "$plist" >/dev/null
	while (( i < 120 )); do
		last_line=$(launchctl print "${gui}/${PROBE_LABEL}" 2>/dev/null | sed -n 's/^[[:space:]]*last exit code = //p' | tail -n 1 || true)
		if [[ -n $last_line && $last_line != '(never exited)' ]]; then
			exit_code=${last_line%%[^0-9]*}
			break
		fi
		sleep 0.25
		i=$((i + 1))
	done
	launchctl bootout "${gui}/${PROBE_LABEL}" 2>/dev/null || true
	rm -f "$plist"
	[[ -n $exit_code ]] || {
		print -u2 "error: probe LaunchAgent did not finish within 30s"
		exit 1
	}
	print -r -- "$exit_code"
}

probe_py() {
	python3 - "$@" <<'PY'
import json, os, struct, sys, zlib

def load(path):
    try:
        return json.loads(open(path, encoding="utf-8").read())
    except Exception:
        return None

def window_counts(path):
    obj = load(path)
    data = obj.get("data") if isinstance(obj, dict) else None
    if not isinstance(data, list):
        print("0 0"); return
    acc, wid = 0, ""
    for w in data:
        if not isinstance(w, dict):
            continue
        a = w.get("accessible")
        if a is None or a is True:
            acc += 1
            if not wid and w.get("id") is not None:
                wid = str(w.get("id"))
    print(len(data), acc, wid)

def ax_count(path):
    obj = load(path)
    data = obj.get("data") if isinstance(obj, dict) else None
    n = 0
    if isinstance(data, list):
        n = len(data)
    elif isinstance(data, dict):
        for k in ("elements", "nodes", "children", "tree"):
            v = data.get(k)
            if isinstance(v, list):
                n = len(v)
                break
        else:
            n = json.dumps(data).count('"ref"')
    print(n)

def paeth(a, b, c):
    p = a + b - c
    pa, pb, pc = abs(p - a), abs(p - b), abs(p - c)
    if pa <= pb and pa <= pc:
        return a
    return b if pb <= pc else c

def png_stats(path):
    try:
        data = open(path, "rb").read()
    except OSError:
        print("0 0"); return
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        print("0 0"); return
    i, idat, w, h, bit, ct = 8, b"", 0, 0, 0, 0
    while i + 8 <= len(data):
        n = struct.unpack(">I", data[i:i+4])[0]
        typ, payload = data[i+4:i+8], data[i+8:i+8+n]
        i += 12 + n
        if typ == b"IHDR":
            w, h, bit, ct = struct.unpack(">IIBB", payload[:10])
        elif typ == b"IDAT":
            idat += payload
        elif typ == b"IEND":
            break
    bpp = {0: 1, 2: 3, 3: 1, 4: 2, 6: 4}.get(ct)
    if w <= 0 or h <= 0 or not idat or bpp is None or bit != 8:
        print("0 0"); return
    raw = zlib.decompress(idat)
    stride, prev, pos = w * bpp, bytearray(w * bpp), 0
    seen = set()
    try:
        for _ in range(h):
            ft = raw[pos]; pos += 1
            row = bytearray(raw[pos:pos+stride]); pos += stride
            for x in range(stride):
                a = row[x-bpp] if x >= bpp else 0
                b, c = prev[x], prev[x-bpp] if x >= bpp else 0
                if ft == 1:
                    row[x] = (row[x] + a) & 255
                elif ft == 2:
                    row[x] = (row[x] + b) & 255
                elif ft == 3:
                    row[x] = (row[x] + ((a + b) // 2)) & 255
                elif ft == 4:
                    row[x] = (row[x] + paeth(a, b, c)) & 255
                elif ft != 0:
                    raise ValueError("filter")
            prev = row
            for x in range(0, len(row), bpp):
                seen.add(row[x:x+bpp])
                if len(seen) >= 2:
                    print("1 2"); return
    except Exception:
        print("0 0"); return
    print("1", len(seen))

def doctor_fields(path):
    obj = load(path) or {}
    def sh(name, val):
        print(f"{name}={val}")
    sh("perm", json.dumps(str(obj.get("permission", ""))))
    sh("status", json.dumps(str(obj.get("device_status", ""))))
    sh("doctor_ok", "1" if obj.get("ok") else "0")
    sh("interactive", "1" if obj.get("interactive_session") else "0")

def write_result(path):
    def i(name):
        try:
            return int(os.environ.get(name, "0"))
        except ValueError:
            return 0
    def b(name):
        return os.environ.get(name, "") == "1"
    obj = {
        "combo_id": os.environ.get("PROBE_COMBO", ""),
        "interactive_session": b("PROBE_INTERACTIVE"),
        "doctor_ok": b("PROBE_DOCTOR_OK"),
        "doctor_permission": os.environ.get("PROBE_DOCTOR_PERM", ""),
        "doctor_device_status": os.environ.get("PROBE_DOCTOR_STATUS", ""),
        "doctor_exit": i("PROBE_DOCTOR_EXIT"),
        "window_count": i("PROBE_WINDOWS"),
        "accessible_window_count": i("PROBE_ACCESSIBLE"),
        "ax_element_count": i("PROBE_AX"),
        "ax_nonempty": i("PROBE_AX") > 0,
        "png_decodable": b("PROBE_PNG_OK"),
        "png_unique_colors": i("PROBE_PNG_COLORS"),
        "png_not_monochrome": i("PROBE_PNG_COLORS") >= 2,
        "aru_cs_identifier": os.environ.get("PROBE_ARU_ID", ""),
        "desktop_cs_identifier": os.environ.get("PROBE_DESKTOP_ID", ""),
    }
    open(path, "w", encoding="utf-8").write(json.dumps(obj, indent=2, sort_keys=True) + "\n")
    print("wrote", path)

cmd = sys.argv[1]
globals()[cmd](*sys.argv[2:])
PY
}

cmd_reset() {
	require_darwin reset
	print "resetting Accessibility and ScreenCapture for $ARU_BUNDLE_ID and $DESKTOP_BUNDLE_ID"
	local svc id rc
	for svc in Accessibility ScreenCapture; do
		for id in "$ARU_BUNDLE_ID" "$DESKTOP_BUNDLE_ID"; do
			rc=0
			tccutil reset "$svc" "$id" || rc=$?
			print "tccutil reset $svc $id exit=$rc"
		done
	done
}

cmd_check() {
	require_darwin check
	require_file "${ARU_BIN}"
	require_file "${DESKTOP_BIN}"
	mkdir -p -m 0700 "$PROBE_DIR"
	local doctor_out="${PROBE_DIR}/doctor.out" doctor_err="${PROBE_DIR}/doctor.err"
	local win_out="${PROBE_DIR}/windows.out" win_err="${PROBE_DIR}/windows.err"
	local snap_out="${PROBE_DIR}/snapshot.out" snap_err="${PROBE_DIR}/snapshot.err"
	local shot_out="${PROBE_DIR}/screenshot.out" shot_err="${PROBE_DIR}/screenshot.err"
	local shot_png="${PROBE_DIR}/shot.png" result="${PROBE_DIR}/result.json"
	rm -f "$shot_png"
	local doctor_exit ax=0 png_ok=0 png_colors=0 windows=0 accessible=0 wid=""
	print "check: LaunchAgent exec aru node doctor (TCC subject aru-node)"
	doctor_exit=$(run_launchagent_exec "$doctor_out" "$doctor_err" "$ARU_BIN" node doctor --desktop-bin "$DESKTOP_BIN")
	print "check: LaunchAgent exec agent-desktop list-windows (TCC subject agent-desktop)"
	run_launchagent_exec "$win_out" "$win_err" "$DESKTOP_BIN" list-windows >/dev/null
	local counts
	counts=$(probe_py window_counts "$win_out")
	windows=${counts[(w)1]:-0}
	accessible=${counts[(w)2]:-0}
	wid=${counts[(w)3]:-}
	if [[ -n $wid ]]; then
		print "check: snapshot/screenshot (id omitted from result; counts only)"
		run_launchagent_exec "$snap_out" "$snap_err" "$DESKTOP_BIN" snapshot --window-id "$wid" >/dev/null
		ax=$(probe_py ax_count "$snap_out")
		run_launchagent_exec "$shot_out" "$shot_err" "$DESKTOP_BIN" screenshot --window-id "$wid" "$shot_png" >/dev/null
		if [[ -f $shot_png ]]; then
			local ps
			ps=$(probe_py png_stats "$shot_png")
			png_ok=${ps[(w)1]:-0}
			png_colors=${ps[(w)2]:-0}
			rm -f "$shot_png"
		fi
	fi
	local doctor_ok=0 perm="" status="" interactive=0
	[[ -s $doctor_out ]] && eval "$(probe_py doctor_fields "$doctor_out")"
	PROBE_ARU_ID=$(codesign_id "$ARU_BIN")
	PROBE_DESKTOP_ID=$(codesign_id "$DESKTOP_BIN")
	export PROBE_INTERACTIVE=$interactive PROBE_DOCTOR_OK=$doctor_ok
	export PROBE_DOCTOR_PERM=$perm PROBE_DOCTOR_STATUS=$status PROBE_DOCTOR_EXIT=$doctor_exit
	export PROBE_WINDOWS=$windows PROBE_ACCESSIBLE=$accessible PROBE_AX=$ax
	export PROBE_PNG_OK=$png_ok PROBE_PNG_COLORS=$png_colors
	export PROBE_ARU_ID PROBE_DESKTOP_ID
	probe_py write_result "$result"
	print "doctor_exit=$doctor_exit windows=$windows accessible=$accessible ax=$ax png_ok=$png_ok png_colors=$png_colors"
	print "result=$result"
}

cmd_quarantine() {
	require_darwin quarantine
	[[ -n $RELEASE_URL ]] || {
		print -u2 "error: set RELEASE_URL to a Release asset URL"
		exit 2
	}
	mkdir -p -m 0700 "$PROBE_DIR"
	local dest="${PROBE_DIR}/downloaded-aru" q=0 ver_rc=0
	rm -f "$dest"
	curl -L --fail --output "$dest" "$RELEASE_URL"
	chmod +x "$dest"
	if xattr -l "$dest" 2>/dev/null | grep -Fq com.apple.quarantine; then
		q=1
	fi
	set +e
	"$dest" version >/dev/null 2>"${PROBE_DIR}/version.err"
	ver_rc=$?
	set -e
	python3 -c 'import json,os,sys; p=sys.argv[1]; d=sys.argv[2]; q=int(sys.argv[3]); v=int(sys.argv[4]); open(p,"w",encoding="utf-8").write(json.dumps({"bytes":os.path.getsize(d),"quarantine_xattr":q==1,"version_exit":v,"version_ran":v==0},indent=2,sort_keys=True)+"\n")' \
		"${PROBE_DIR}/quarantine.json" "$dest" "$q" "$ver_rc"
	print "quarantine_xattr=$q version_exit=$ver_rc"
}

(( $# >= 1 )) || usage
case $1 in
	reset) cmd_reset ;;
	check) cmd_check ;;
	quarantine) cmd_quarantine ;;
	*) usage ;;
esac
