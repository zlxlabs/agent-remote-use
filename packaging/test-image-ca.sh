#!/bin/sh
set -eu

# Requires locally cached golang:1.25 and python:3.12-slim images and build cache.
name="aru-ca-test-$$"
tmpdir=$(mktemp -d)
cleanup() {
  docker rm -f "$name-gateway" "$name-receiver" "$name-inspect" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
  docker volume rm "$name-data" >/dev/null 2>&1 || true
  docker image rm "$name" "$name-trusted" "$name-build" >/dev/null 2>&1 || true
  rm -rf "$tmpdir"
}
trap cleanup EXIT HUP INT TERM

wait_log() {
  timeout "$1" python3 - "$2" "$3" <<'PYWAIT'
import subprocess, sys
p = subprocess.Popen(['docker', 'logs', '-f', sys.argv[1]], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
for line in p.stdout:
    if sys.argv[2] in line:
        p.terminate()
        p.wait()
        sys.exit(0)
sys.exit(1)
PYWAIT
}

docker image inspect golang:1.25 python:3.12-slim >/dev/null

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -keyout "$tmpdir/key.pem" \
  -out "$tmpdir/root.pem" -subj '/CN=receiver' -addext 'subjectAltName=DNS:receiver' \
  -addext 'basicConstraints=critical,CA:TRUE' >/dev/null 2>&1
cat > "$tmpdir/server.py" <<'PY'
import http.server, ssl
class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers['Content-Length']))
        print('POST', flush=True)
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"errcode":0}')
    def log_message(self, *args):
        pass
server = http.server.HTTPServer(('0.0.0.0', 8443), Handler)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain('/work/root.pem', '/work/key.pem')
server.socket = ctx.wrap_socket(server.socket, server_side=True)
print('READY', flush=True)
server.serve_forever()
PY
# Insert the fixture root into the build stage only. The final-stage COPY is
# responsible for carrying it across the same boundary as the system roots.
root64=$(base64 -w 0 "$tmpdir/root.pem")
awk -v root="$root64" '/^FROM scratch/ { print "RUN printf %s " root " | base64 -d >> /etc/ssl/certs/ca-certificates.crt" } { print }' Dockerfile > "$tmpdir/Dockerfile"
# Seed the unchanged Go base with the caller's already-downloaded module cache.
# BuildKit then builds the actual Dockerfile with networking disabled.
cache=${GOMODCACHE:-"$HOME/go/pkg/mod"}/cache/download
docker build --network none -t "$name-build" -f - "$cache" <<'DOCKER'
FROM golang:1.25
COPY . /go/pkg/mod/cache/download/
DOCKER
docker build --network none --build-context "golang:1.25=docker-image://$name-build" -t "$name" .
docker build --network none --build-context "golang:1.25=docker-image://$name-build" -f "$tmpdir/Dockerfile" -t "$name-trusted" .
docker network create --internal "$name" >/dev/null
docker volume create "$name-data" >/dev/null
docker run --rm --network none -v "$name-data:/data" python:3.12-slim chmod 777 /data
docker create --name "$name-receiver" --network "$name" --network-alias receiver \
  python:3.12-slim python /work/server.py >/dev/null
docker cp "$tmpdir" "$name-receiver:/work"
docker start "$name-receiver" >/dev/null
wait_log 20 "$name-receiver" READY
token=$(docker run --rm --network none -v "$name-data:/data" "$name-trusted" gateway init --data-dir /data)
docker run -d --name "$name-gateway" --network "$name" -v "$name-data:/data" \
  -e ARU_ALERT_WEBHOOK_URL=https://receiver:8443/ "$name-trusted" \
  gateway run --listen 0.0.0.0:8080 --data-dir /data >/dev/null
wait_log 20 "$name-gateway" "listening on"
docker exec "$name-gateway" /aru admin alert test --gateway http://127.0.0.1:8080 --token "$token"
test "$(docker logs "$name-receiver" 2>&1 | grep -c '^POST$')" = 1

docker rm -f "$name-gateway" >/dev/null
docker run -d --name "$name-gateway" --network "$name" -v "$name-data:/data" \
  -e ARU_ALERT_WEBHOOK_URL=https://receiver:8443/ "$name" \
  gateway run --listen 0.0.0.0:8080 --data-dir /data >/dev/null
wait_log 20 "$name-gateway" "listening on"
if docker exec "$name-gateway" /aru admin alert test --gateway http://127.0.0.1:8080 --token "$token" >"$tmpdir/error" 2>&1; then
  echo 'untrusted certificate unexpectedly succeeded' >&2
  exit 1
fi
grep -q "alert webhook request failed" "$tmpdir/error"
test "$(docker logs "$name-receiver" 2>&1 | grep -c '^POST$')" = 1
docker create --name "$name-inspect" "$name" >/dev/null
docker cp "$name-inspect:/etc/ssl/certs/ca-certificates.crt" "$tmpdir/bundle"
docker rm "$name-inspect" >/dev/null
test -s "$tmpdir/bundle"
test "$(docker image inspect --format '{{.Config.User}}' "$name")" = '65532:65532'

# Seed an overdue quarantine before starting the actual Run entry point.
docker rm -f "$name-gateway" "$name-receiver" >/dev/null
docker run --rm --network none -v "$name-data:/data" python:3.12-slim python -c '
import sqlite3, time
now = int(time.time()) - 3600
with sqlite3.connect("/data/aru.db") as db:
    db.execute("INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)", ("test-device", "test-resource", "quarantined", "test", now, "test-lease", "test", now))
'
docker create --name "$name-receiver" --network "$name" --network-alias receiver \
  python:3.12-slim python /work/server.py >/dev/null
docker cp "$tmpdir" "$name-receiver:/work"
docker start "$name-receiver" >/dev/null
wait_log 20 "$name-receiver" READY
# Observe the first scanner tick, rather than invoking the scan function.
docker run -d --name "$name-gateway" --network "$name" -v "$name-data:/data" \
  -e ARU_ALERT_WEBHOOK_URL=https://receiver:8443/ "$name-trusted" \
  gateway run --listen 0.0.0.0:8080 --data-dir /data >/dev/null
wait_log 80 "$name-receiver" POST
test "$(docker logs "$name-receiver" 2>&1 | grep -c '^POST$')" = 1

docker rm -f "$name-gateway" "$name-receiver" >/dev/null
docker create --name "$name-receiver" --network "$name" --network-alias receiver \
  python:3.12-slim python /work/server.py >/dev/null
docker cp "$tmpdir" "$name-receiver:/work"
docker start "$name-receiver" >/dev/null
wait_log 20 "$name-receiver" READY
docker run -d --name "$name-gateway" --network "$name" -v "$name-data:/data" \
  "$name-trusted" gateway run --listen 0.0.0.0:8080 --data-dir /data >/dev/null
wait_log 20 "$name-gateway" alert-disabled
# Cover a full scanner interval; a received POST is an immediate failure.
status=0
wait_log 70 "$name-receiver" POST || status=$?
test "$status" = 124
test "$(docker inspect --format '{{.State.Running}}' "$name-gateway")" = true
test "$(docker inspect --format '{{.State.Running}}' "$name-receiver")" = true
