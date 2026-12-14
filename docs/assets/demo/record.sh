#!/bin/sh
# Records the README terminal demo from real bilge output.
#
# Run from the repository root (needs Docker):
#
#   docker build -f deploy/docker/Dockerfile -t bilge:demo .
#   docker run --rm --user 0 -v "$PWD/docs/assets/demo:/demo" \
#     --entrypoint sh bilge:demo /demo/record.sh > docs/assets/demo/cast.txt
#   go run ./tools/termcast -in docs/assets/demo/cast.txt -out docs/assets/demo.svg
#
# cast.txt holds scenes separated by "#scene"; lines starting with "$ " are
# typed commands, everything else is their output.
set -eu
export NO_COLOR=1 HOME=/root BILGE_PASSPHRASE=demo-passphrase-not-secret
. /demo/setup.sh
cd /root/dr
cp /demo/bilge.yaml .
bilge backup >/dev/null 2>&1 # first full backup, off camera

# Something changes upstream before the next nightly run.
cd /tmp/work/payments-api
echo idempotency >>CHANGES.md && git commit -qam "Add idempotency keys to refunds"
git push -q /srv/git/acme/payments-api.git main
cd /root/dr

run() {
  echo "\$ $*"
  "$@" 2>&1 || true
}
scene() { echo "#scene"; }

scene
run bilge backup
scene
run bilge verify
run bilge drill
scene
run bilge restore --unit acme/payments-api --to local:./payments-api
run git -C payments-api log --oneline -3
scene
run bilge restore --unit acme/payments-api --to git:file:///srv/git/acme/payments-api.git
