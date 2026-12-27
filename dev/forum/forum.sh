#!/bin/sh
# A throwaway Discourse for the integration tests. See dev/README.md.
#   forum.sh up | seed | logs | down
# DISCOURSE_TAG picks the version, REQS_PER_MINUTE and REQS_PER_DAY the limits.
# FORUM_NAME and FORUM_PORT set apart a second forum.
set -eu
cd "$(dirname "$0")"
net="dbridge-forum${FORUM_NAME:+-$FORUM_NAME}"
port="${FORUM_PORT:-8090}"
case "${1:-}" in
up)
  docker network inspect $net >/dev/null 2>&1 || docker network create "$net" >/dev/null
  docker run -d --name $net-pg --network $net --network-alias postgres \
    -e POSTGRES_USER=discourse -e POSTGRES_PASSWORD=discourse -e POSTGRES_DB=discourse \
    pgvector/pgvector:pg18 >/dev/null
  docker run -d --name $net-redis --network $net --network-alias redis valkey/valkey:8-alpine >/dev/null
  until docker exec $net-pg pg_isready -qU discourse; do sleep 1; done
  docker run -d --name $net-app --network $net -p "127.0.0.1:$port:80" \
    -e DISCOURSE_HOSTNAME=localhost -e DISCOURSE_DEVELOPER_EMAILS=admin@example.com \
    -e DISCOURSE_DB_HOST=postgres -e DISCOURSE_DB_NAME=discourse \
    -e DISCOURSE_DB_USERNAME=discourse -e DISCOURSE_DB_PASSWORD=discourse \
    -e DISCOURSE_REDIS_HOST=redis -e DISCOURSE_SMTP_ADDRESS=localhost \
    -e DISCOURSE_MAX_USER_API_REQS_PER_MINUTE="${REQS_PER_MINUTE:-50}" \
    -e DISCOURSE_MAX_USER_API_REQS_PER_DAY="${REQS_PER_DAY:-4000}" \
    -e UNICORN_WORKERS=2 \
    "discourse/discourse:${DISCOURSE_TAG:-latest}" >/dev/null
  until curl -sf -o /dev/null "http://localhost:$port/srv/status"; do sleep 2; done
  ;;
seed)
  docker exec -i -u 0 $net-app sh -c "rm -f /tmp/seed.rb; cat > /tmp/seed.rb; chmod 644 /tmp/seed.rb" < seed.rb
  docker exec -e FORUM_PORT="$port" -e NO_REACTIONS="${NO_REACTIONS:-}" -u discourse -w /var/www/discourse $net-app \
    bundle exec rails runner /tmp/seed.rb | sed -n 's/^SEED //p'
  ;;
logs) docker logs -f $net-app ;;
down)
  docker rm -f $net-app $net-redis $net-pg >/dev/null 2>&1 || true
  docker network rm $net >/dev/null 2>&1 || true
  ;;
*) sed -n '2,5p' "$0"; exit 2 ;;
esac
