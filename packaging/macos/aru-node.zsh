#!/bin/zsh
# LaunchAgent starts this script; the script execs aru node.
# launchd must not start aru directly: macOS would attribute TCC to aru,
# and agent-desktop permissions would fail (all denied).
set -euo pipefail
: "${ARU_BIN:?ARU_BIN is the aru executable}"
: "${ARU_GATEWAY:?}"
: "${ARU_TOKEN:?}"
: "${ARU_DEVICE:?}"
: "${ARU_DATA_DIR:?}"
exec "$ARU_BIN" node run --gateway "$ARU_GATEWAY" --token "$ARU_TOKEN" --device "$ARU_DEVICE" --data-dir "$ARU_DATA_DIR"
