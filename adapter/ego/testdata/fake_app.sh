#!/bin/sh
set -eu
[ "$#" -eq 2 ] || exit 41
case "$1" in --ego-server-name=aru-*) ;; *) exit 42 ;; esac
case "$2" in --user-data-dir=*) ;; *) exit 43 ;; esac
printf '%s\n%s\n' "$1" "$2" > "$EGO_APP_ARGV"
dir=${2#--user-data-dir=}
printf '%s' "$$" > "$dir/fake.pid"
while [ ! -e "$dir/aru-close.request" ]; do
  printf x >> "$dir/heartbeat"
  sleep 0.02
done
rm "$dir/aru-close.request"
