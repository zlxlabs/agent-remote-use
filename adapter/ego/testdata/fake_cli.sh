#!/bin/sh
set -eu
if [ "$#" -eq 1 ] && [ "$1" = "--version" ]; then
  printf 'fake-ego-browser 1.0\n'
  exit 0
fi
[ "$#" -eq 2 ] || exit 51
case "$1" in --ego-server-name=aru-*) ;; *) exit 52 ;; esac
[ "$2" = "nodejs" ] || exit 53
printf '%s\n%s\n' "$1" "$2" > "$EGO_CLI_ARGV"
script=$(cat)
case "$script" in
  *RUN_HANG*)
    # Arm a private FIFO beside the test's stdin log before publishing the
    # marker. Holding both ends keeps the same CLI PID blocked until killed;
    # unlinking the gate prevents another invocation from releasing it.
    hang_dir=$(mktemp -d "${EGO_CLI_STDIN}.hang.XXXXXX")
    mkfifo "$hang_dir/gate"
    exec 3<> "$hang_dir/gate"
    rm "$hang_dir/gate"
    rmdir "$hang_dir"
    ;;
esac
printf '%s' "$script" > "$EGO_CLI_STDIN"
if [ -n "${EGO_CLI_STDIN_LOG:-}" ]; then
  pid=
  pid_file=$EGO_FAKE_PROFILE_DIR/aru-ego.pid
  if [ -f "$pid_file" ]; then read -r pid start < "$pid_file"; fi
  printf '===CALL===\n%s\n===PID=== %s\n' "$script" "$pid" >> "$EGO_CLI_STDIN_LOG"
fi
if [ "${EGO_CLI_MODE:-}" = "guide" ] && [ ! -e "$EGO_READY_MARKER" ]; then
  printf 'Finish setting up your browser\n' >&2
  exit 0
fi
host=$(dirname "$0")/fake_js_host.py
case "$script" in
  *listTaskSpaces*)
    printf '%s' "$script" | python3 "$host" exec
    exit $?
    ;;
esac
space=$(printf '%s\n' "$script" | sed -n '1s/.*"space":"\([^"]*\)".*/\1/p')
if [ -n "$space" ] && [ -n "${EGO_FAKE_SPACES:-}" ]; then python3 "$host" append "$space"; fi
case "$script" in
  *RUN_HOLD_STDOUT*)
    # The stdout holder must outlive the assertion that checks it is alive.
    # It blocks on the gate the test controls instead of on a fixed sleep.
    if [ -z "${EGO_HOLD_GATE:-}" ]; then
      echo "EGO_HOLD_GATE is required for RUN_HOLD_STDOUT" >&2
      exit 61
    fi
    cat "$EGO_HOLD_GATE" &
    echo "$!" > "$EGO_HOLD_PID"
    wait
    ;;
  *RUN_HANG*) exec cat <&3 ;;
esac
case "$script" in
  *'Browser.close'*) : > "$EGO_FAKE_PROFILE_DIR/aru-close.request" ;;
esac
output_path=$(printf '%s\n' "$script" | sed -n '1s/.*"output":"\([^"]*\)".*/\1/p')
if [ -z "$output_path" ]; then
  output_path=${EGO_FAKE_OUTPUT_PATH:-}
  if [ -n "${EGO_FAKE_OUTPUT_PATH_FILE:-}" ] && [ -f "$EGO_FAKE_OUTPUT_PATH_FILE" ]; then
    IFS= read -r output_path < "$EGO_FAKE_OUTPUT_PATH_FILE"
  fi
fi
if [ -n "$output_path" ] && [ "${EGO_FAKE_SKIP_OUTPUT:-}" != "1" ]; then
  mkdir -p "$(dirname "$output_path")"
  printf 'ego-output-bytes' > "$output_path"
fi
printf 'fake stdout\n'
printf '%s\n' "$script" >&2
