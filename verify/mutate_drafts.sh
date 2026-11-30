#!/bin/sh
# Flip each design switch of drafts/drafts.qnt in a scratch copy and check that the
# simulation finds a violation of `simSafety`.
set -e
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for sw in CAS SEAL FIND EXACT LEASE ROOTS; do
  cp drafts/drafts_sim.qnt "$tmp"/
  sed "s/pure val $sw = true/pure val $sw = false/" drafts/drafts.qnt > "$tmp/drafts.qnt"
  if (cd "$tmp" && quint run drafts_sim.qnt --main=draftsSim --init=simInit --step=simStep --invariant=simSafety --max-steps=60 --max-samples=200000 | grep -q '^\[violation\]'); then
    echo "caught: $sw = false"
  else
    echo "not caught: $sw = false"
    exit 1
  fi
done
