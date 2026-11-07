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
printf '%s' "$script" > "$EGO_CLI_STDIN"
if [ -n "${EGO_CLI_STDIN_LOG:-}" ]; then
  printf '===CALL===\n%s\n' "$script" >> "$EGO_CLI_STDIN_LOG"
fi
if [ "${EGO_CLI_MODE:-}" = "guide" ] && [ ! -e "$EGO_READY_MARKER" ]; then
  printf 'Finish setting up your browser\n' >&2
  exit 0
fi
case "$script" in
  *listTaskSpaces*)
    prefix=$(printf '%s\n' "$script" | sed -n '1s/^const prefix = "\(.*\)";$/\1/p')
    if [ -n "${EGO_FAKE_SPACES:-}" ] && [ -f "$EGO_FAKE_SPACES" ]; then
      if [ "${EGO_CLEAN_FAIL:-}" = "1" ]; then
        printf 'fake task space finish failed\n' >&2
        exit 70
      fi
      grep -v "^$prefix" "$EGO_FAKE_SPACES" > "$EGO_FAKE_SPACES.next" || true
      mv "$EGO_FAKE_SPACES.next" "$EGO_FAKE_SPACES"
    fi
    ;;
  *)
    space=$(printf '%s\n' "$script" | sed -n '1s/.*"space":"\([^"]*\)".*/\1/p')
    if [ -n "$space" ] && [ -n "${EGO_FAKE_SPACES:-}" ]; then
      printf '%s\n' "$space" >> "$EGO_FAKE_SPACES"
    fi
    ;;
esac
case "$script" in
  *RUN_HOLD_STDOUT*) sleep 60 & echo "$!" > "$EGO_HOLD_PID"; wait ;;
  *RUN_HANG*) exec sleep 60 ;;
esac
case "$script" in
  *'Browser.close'*) : > "$EGO_FAKE_PROFILE_DIR/aru-close.request" ;;
esac
output_path=${EGO_FAKE_OUTPUT_PATH:-}
if [ -n "${EGO_FAKE_OUTPUT_PATH_FILE:-}" ] && [ -f "$EGO_FAKE_OUTPUT_PATH_FILE" ]; then
  IFS= read -r output_path < "$EGO_FAKE_OUTPUT_PATH_FILE"
fi
if [ -n "$output_path" ]; then
  mkdir -p "$(dirname "$output_path")"
  printf 'ego-output-bytes' > "$output_path"
fi
printf 'fake stdout\n'
printf '%s\n' "$script" >&2
