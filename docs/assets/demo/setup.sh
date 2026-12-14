#!/bin/sh
# Creates the sample repositories used by record.sh and console.sh.
set -eu
export GIT_AUTHOR_NAME="Ada Example" GIT_AUTHOR_EMAIL=ada@example.com
export GIT_COMMITTER_NAME="Ada Example" GIT_COMMITTER_EMAIL=ada@example.com

# Small repositories with history, tags and a release branch.
mkdir -p /srv/git/acme /tmp/work /root/dr
for r in ${REPOS:-payments-api web-portal infra}; do
  git init -q -b main "/tmp/work/$r"
  cd "/tmp/work/$r"
  for i in 1 2 3 4 5 6 7 8; do
    echo "change $i" >>CHANGES.md
    git add -A && git commit -q -m "Change $i"
  done
  git tag v1.4.0
  git checkout -q -b release/2026.12 && echo fix >>CHANGES.md && git commit -qam "Hotfix" && git checkout -q main
  git clone -q --bare "/tmp/work/$r" "/srv/git/acme/$r.git"
done
