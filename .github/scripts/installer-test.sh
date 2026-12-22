#!/usr/bin/env bash
# Use real Go environment resolution but intercept the final installation.
set -euo pipefail
installer="$PWD/install.sh"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
mkdir -p gortexa/tools fake custom
export GOENV="$PWD/env" GORTEXA_REF=v1 REAL_GO
REAL_GO=$(command -v go)
unset GOPRIVATE GOPROXY GOFLAGS GOBIN GORTEXA_DIR
printf 'GOPRIVATE=github.com/private-fixture/*\nGOPROXY=https://proxy.invalid\nGOFLAGS=-trimpath\nGOBIN=%s/persisted\n' "$PWD" > "$GOENV"
cp env original
cat > fake/go <<'SH'
#!/usr/bin/env bash
if [[ $1 == -C ]]; then
  [[ "$*" == "-C tools install tool" && $GOWORK == off && $GOFLAGS == -mod=readonly ]] || exit 3
  echo "$GOBIN" >> ../calls
  exit "${FAIL_INSTALL:-0}"
fi
exec "$REAL_GO" "$@"
SH
chmod +x fake/go
export PATH="$PWD/fake:$PATH"
echo 'module github.com/yshengliao/gortexa' > gortexa/go.mod
echo 'module example.org/tools' > gortexa/tools/go.mod
touch gortexa/tools/go.sum
git -C gortexa init -q
git -C gortexa add .
git -C gortexa -c user.name=test -c user.email=test@example.org commit -qm initial
git -C gortexa tag v1
check() {
  local status=0
  bash "$installer" >log 2>&1 || status=$?
  test "$status" = "$1"
  cmp env original
  if grep -q private-fixture log; then exit 1; fi
}
check 0
export GOBIN="$PWD/custom"
check 0
FAIL_INSTALL=7 check 7
git -C gortexa -c user.name=test -c user.email=test@example.org commit -qm changed --allow-empty
check 1
git -C gortexa tag v2
echo changed >> gortexa/tools/go.sum
GORTEXA_REF=v2 check 1
grep -q changed gortexa/tools/go.sum
printf '%s\n' "$PWD/persisted" "$GOBIN" "$GOBIN" | cmp - calls
