#!/bin/zsh
# LaunchAgent starts this script; the script execs aru node.
# After exec, TCC responsible is aru-node (the aru binary). Grant
# Accessibility and Screen Recording to aru-node and agent-desktop.
set -euo pipefail
: "${ARU_BIN:?ARU_BIN is the aru executable}"
: "${ARU_GATEWAY:?}"
: "${ARU_TOKEN:?}"
: "${ARU_DEVICE:?}"
: "${ARU_DATA_DIR:?}"
allow_exec_args=()
if [[ "${ARU_ALLOW_EXEC:-}" == "1" ]]; then
	allow_exec_args=(--allow-exec)
fi
exec "$ARU_BIN" node run --gateway "$ARU_GATEWAY" --device "$ARU_DEVICE" --data-dir "$ARU_DATA_DIR" ${allow_exec_args[@]}
