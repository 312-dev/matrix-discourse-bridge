#!/bin/sh
# A throwaway Synapse and bridge for the integration tests. See dev/README.md.
#   matrix.sh up DIR | restart DIR | down DIR
# DIR gets the bridge's program, configuration, database and log.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
dir="$(mkdir -p "${2:?give a directory}" && cd "$2" && pwd)"
name=dbridge-synapse

stop_bridge() {
  if [ -f "$dir/bridge.pid" ]; then
    kill "$(cat "$dir/bridge.pid")" 2>/dev/null || true
    while kill -0 "$(cat "$dir/bridge.pid")" 2>/dev/null; do sleep 0.2; done
    rm -f "$dir/bridge.pid"
  fi
}

start_bridge() {
  (cd "$here/../.." && go build -o "$dir/bridge" ./cmd/matrix-discourse-bridge)
  cd "$dir"
  nohup ./bridge -c config.yaml >"$dir/bridge.out" 2>&1 &
  echo $! >"$dir/bridge.pid"
}

case "${1:-}" in
up)
  stop_bridge
  docker rm -fv $name >/dev/null 2>&1 || true
  rm -f "$dir"/bridge.db* "$dir"/*.yaml "$dir"/logs/*
  cp "$here/bridge.yaml" "$dir/config.yaml"
  (cd "$here/../.." && go build -o "$dir/bridge" ./cmd/matrix-discourse-bridge)
  (cd "$dir" && ./bridge -c config.yaml -g -r registration.yaml >/dev/null)
  docker create --name $name -p 127.0.0.1:8018:8008 -e UID=0 -e GID=0 \
    ghcr.io/element-hq/synapse:latest >/dev/null
  mkdir -p "$dir/synapse"
  cp "$here/homeserver.yaml" "$here/doublepuppet.yaml" "$dir/registration.yaml" "$dir/synapse/"
  docker cp "$dir/synapse/." $name:/data/ >/dev/null
  docker start $name >/dev/null
  until curl -sf -o /dev/null http://localhost:8018/_matrix/client/versions; do sleep 0.5; done
  for user in alice bob; do
    docker exec $name register_new_matrix_user -c /data/homeserver.yaml -u $user -p $user --no-admin >/dev/null
  done
  start_bridge
  ;;
restart) stop_bridge; start_bridge ;;
down) stop_bridge; docker rm -fv $name >/dev/null 2>&1 || true ;;
*) sed -n '2,4p' "$0"; exit 2 ;;
esac
