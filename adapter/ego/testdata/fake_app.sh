#!/bin/sh
set -eu
[ "$#" -eq 2 ] || exit 41
case "$1" in --ego-server-name=aru-*) ;; *) exit 42 ;; esac
case "$2" in --user-data-dir=*) ;; *) exit 43 ;; esac
printf '%s\n%s\n' "$1" "$2" > "$EGO_APP_ARGV"
dir=${2#--user-data-dir=}
printf '%s' "$$" > "$dir/fake.pid"
tick=0
while [ ! -e "$dir/aru-close.request" ]; do
  printf x >> "$dir/heartbeat"
  tick=$((tick + 1))
  # Publish the tick counter only after the heartbeat byte reached the file,
  # so a reader can synchronize on that write instead of on a wall clock.
  printf '%s\n' "$tick" > "$dir/heartbeat.tick"
  sleep 0.02
done
rm "$dir/aru-close.request"
