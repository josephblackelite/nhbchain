#!/bin/bash
if [ -z "${NHB_RPC_JWT_SECRET:-}" ] || [ -z "${NHB_VALIDATOR_PASS:-}" ]; then
  echo "Error: NHB_RPC_JWT_SECRET and NHB_VALIDATOR_PASS must both be set in the environment before running this script."
  exit 1
fi
# Run only a release commit the operator has verified (PL-EXT-126), as deploy_node.sh does.
if ! printf '%s' "${NHB_RELEASE_COMMIT:-}" | grep -Eq '^[0-9a-f]{40}$'; then
  echo "Error: NHB_RELEASE_COMMIT must be set to the full 40-digit id of the release commit you verified."
  exit 1
fi
source ~/.profile
cd /home/ubuntu/nhbchain
git reset --hard
git fetch origin
git checkout --detach "$NHB_RELEASE_COMMIT"
if [ "$(git rev-parse HEAD)" != "$NHB_RELEASE_COMMIT" ]; then
  echo "Error: the checkout is not the commit named in NHB_RELEASE_COMMIT."
  exit 1
fi
if [ "${NHB_REQUIRE_SIGNED_COMMIT:-}" = "yes" ] && ! git verify-commit "$NHB_RELEASE_COMMIT"; then
  echo "Error: the signature of commit $NHB_RELEASE_COMMIT did not verify."
  exit 1
fi
export PATH=$PATH:/usr/local/go/bin
go build -o bin/nhb ./cmd/nhb
# Stop the node binary by its exact process name: a pattern match on "nhb" also stopped
# nhb-cli, nhb-snapshot and anything else with those letters in its command line.
pkill -x nhb
sleep 2
nohup env NHB_RPC_JWT_SECRET="${NHB_RPC_JWT_SECRET}" NHB_VALIDATOR_PASS="${NHB_VALIDATOR_PASS}" NHB_ENV="prod" ./bin/nhb --config config.toml > node.log 2>&1 &
