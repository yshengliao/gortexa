#!/usr/bin/env bash
set -euo pipefail
# Disposable PostgreSQL 18 instances only. The compose integration step
# already pulled the image. All published ports use ephemeral loopback binds.
name="gortexa-role-$$"
network=$(docker network create "$name")
primary=
standby=
barrier=$(mktemp -d)
paused=
cleanup() {
  if [[ -n "$paused" ]]; then docker unpause "$standby" >/dev/null || true; fi
  rm -rf -- "$barrier"
  if [[ -n "$standby" ]]; then docker stop -t 3 "$standby" >/dev/null || true; fi
  if [[ -n "$primary" ]]; then docker stop -t 3 "$primary" >/dev/null || true; fi
  docker network rm "$network" >/dev/null
}
trap cleanup EXIT
options=(--rm --pull never -d --network "$name" --tmpfs /var/lib/postgresql:rw,size=512m -p 127.0.0.1::5432)
primary=$(docker run "${options[@]}" --network-alias writer -e POSTGRES_DB=gortexa -e POSTGRES_HOST_AUTH_METHOD=trust postgres:18)
ready(){
 for _ in {1..40}; do
  if docker exec "$1" pg_isready -h 127.0.0.1 -U postgres -d gortexa >/dev/null;then return 0;fi
  sleep 1
 done
 return 1
}
ready "$primary"
docker exec -u postgres "$primary" sh -ec 'echo "host replication postgres samenet trust" >> "$PGDATA/pg_hba.conf"; pg_ctl reload -D "$PGDATA"'
standby=$(docker run "${options[@]}" --entrypoint bash postgres:18 -ec '
 mkdir -p "$PGDATA"; chown postgres:postgres "$PGDATA"; chmod 0700 "$PGDATA"
 gosu postgres pg_basebackup -h writer -U postgres -D "$PGDATA" -R -X stream -c fast
 exec gosu postgres postgres -D "$PGDATA"')
ready "$standby" || { docker logs "$standby" 2>&1|tail -6;exit 1; }
check(){
 local db
 db=$(docker port "$1" 5432/tcp)
 [[ $db = 127.0.0.1:* ]]
 echo "Checking $2"
 POSTGRES_ROLE_TEST_DSN="postgres://postgres@$db/gortexa?sslmode=disable" POSTGRES_EXPECT_ROLE="$2" CI=true make -s -f Makefile -f - gate <<'MAKE'
gate:
	go test -race -count=1 -tags integration -run '^TestPostgreSQLServerRole$$' -v ./storage ./storage/pghealth
MAKE
}
check "$primary" writer
check "$standby" standby
docker stop -t 4 "$primary" >/dev/null
primary=
docker exec -u postgres "$standby" sh -ec 'pg_ctl promote -w -t 15 -D "$PGDATA"'
check "$standby" writer

# Probe an established connection while the promoted instance cannot reply.
wait_for() {
  for _ in {1..600}; do
    if [[ -f "$barrier/$1" ]]; then return 0; fi
    if ! kill -0 "$test_pid" 2>/dev/null; then break; fi
    sleep 0.1
  done
  echo "Timed out waiting for $1" >&2
  return 1
}
db=$(docker port "$standby" 5432/tcp)
[[ $db = 127.0.0.1:* ]]
POSTGRES_ROLE_TEST_DSN="postgres://postgres@$db/gortexa?sslmode=disable" GORTEXA_PROBE_BARRIER="$barrier" CI=true make -s -f Makefile -f - gate <<'MAKE' &
gate:
	go test -race -count=1 -tags integration -run '^TestStalledReadinessQuery$$' -v ./storage
MAKE
test_pid=$!
wait_for ready
paused=yes
docker pause "$standby" >/dev/null
touch "$barrier/paused"
wait_for finished
docker unpause "$standby" >/dev/null
paused=
touch "$barrier/resumed"
wait "$test_pid"
