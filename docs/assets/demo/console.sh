#!/bin/sh
# Runs the web console on demo data for the README screenshots.
#
#   docker run --rm -d --name bilge-pump-console --user 0 -p 127.0.0.1:8088:8080 \
#     -v "$PWD/docs/assets/demo:/demo" --entrypoint sh bilge-pump:demo /demo/console.sh
#   node docs/assets/demo/screenshots.mjs
set -eu
export HOME=/root BILGE_PUMP_PASSPHRASE=demo-passphrase-not-secret
# Demo-only credential for a throwaway local container.
export BILGE_PUMP_DEMO_ADMIN_PASSWORD=demo-admin-password-not-secret
export REPOS="payments-api web-portal infra mobile-app data-pipeline auth-service docs-site terraform-modules"
. /demo/setup.sh
cd /root/dr
{
  echo "version: 1"
  echo "sources:"
  echo "  - name: acme"
  echo "    type: plaingit"
  echo "    plaingit:"
  echo "      repositories:"
  for r in $REPOS; do
    echo "        - name: acme/$r"
    echo "          url: file:///srv/git/acme/$r.git"
  done
  cat <<'YAML'
destinations:
  - name: nas
    format: kopia
    storage:
      type: filesystem
      filesystem:
        path: /srv/backups/nas
    encryption:
      mode: age
      wrappers:
        - type: passphrase
          passphrase: env:BILGE_PUMP_PASSPHRASE
  - name: offsite
    format: archive
    storage:
      type: filesystem
      filesystem:
        path: /srv/backups/offsite
    encryption:
      mode: age
      wrappers:
        - type: passphrase
          passphrase: env:BILGE_PUMP_PASSPHRASE
policies:
  - name: nightly
    sources: [acme]
    destinations: [nas, offsite]
    schedule:
      cron: "0 2 * * *"
    retention:
      keepLast: 30
      keepDaily: 14
      keepWeekly: 8
    drill:
      enabled: true
      schedule: "0 6 * * 1"
      sampleSize: 3
server:
  listen: ":8080"
  auth:
    local:
      bootstrapAdminPassword: env:BILGE_PUMP_DEMO_ADMIN_PASSWORD
YAML
} >bilge-pump.yaml
exec bilge-pump server -c bilge-pump.yaml
