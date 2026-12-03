#!/bin/bash
# This script wipes existing chain state (nhb-data) and the validator
# keystore, generates a new hot validator key and starts a node from the live
# network's genesis file (config/genesis.relaunch.json, used exactly as
# shipped). It is NOT a routine "redeploy latest code" script despite the
# generic name -- running it against a server with real chain history will
# destroy that history. Guarded behind NHB_CONFIRM_RESET so it cannot run by
# accident.
if [ "${NHB_CONFIRM_RESET:-}" != "yes" ]; then
  echo "Error: this script deletes nhb-data and validator.keystore and starts a fresh node from the shipped genesis."
  echo "Set NHB_CONFIRM_RESET=yes if that is genuinely what you intend to do."
  exit 1
fi
if [ -z "${NHB_VALIDATOR_PASS:-}" ]; then
  echo "Error: NHB_VALIDATOR_PASS must be set in the environment before running this script."
  exit 1
fi

# Run only a release commit the operator has verified (PL-EXT-126): NHB_RELEASE_COMMIT is the
# full 40-digit id of that commit, as published with the release notes. The script used to pull
# whatever main held at that moment and run it as a validator.
if ! printf '%s' "${NHB_RELEASE_COMMIT:-}" | grep -Eq '^[0-9a-f]{40}$'; then
  echo "Error: NHB_RELEASE_COMMIT must be set to the full 40-digit id of the release commit you verified."
  exit 1
fi

export PATH=/usr/local/go/bin:$PATH
cd /home/ubuntu/nhbchain

# Check out exactly that commit and nothing else.
git reset --hard
git fetch origin
git checkout --detach "$NHB_RELEASE_COMMIT"
if [ "$(git rev-parse HEAD)" != "$NHB_RELEASE_COMMIT" ]; then
  echo "Error: the checkout is not the commit named in NHB_RELEASE_COMMIT."
  exit 1
fi
# Optionally refuse a commit whose signature does not verify against the operator's keyring.
if [ "${NHB_REQUIRE_SIGNED_COMMIT:-}" = "yes" ] && ! git verify-commit "$NHB_RELEASE_COMMIT"; then
  echo "Error: the signature of commit $NHB_RELEASE_COMMIT did not verify."
  exit 1
fi

# Build Both Binaries (Core and CLI)
chmod +x scripts/build.sh
./scripts/build.sh

# The node starts from the live network's genesis file, unmodified:
# config.toml's GenesisFile already points at it. Its hash is the chain id, so
# rewriting anything inside it (a validator address, for one) would start a
# different chain that no peer of the live network talks to. Check it before
# anything is deleted.
GENESIS_FILE=config/genesis.relaunch.json
GENESIS_SHA256=10932798a0058ae35b135dae1a6ee1bdf6a8bc528a55c1eeb3e9eaab534f4b3b
LIVE_CHAIN_ID=18346390202490284624
if ! echo "$GENESIS_SHA256  $GENESIS_FILE" | sha256sum -c --status; then
    echo "Error: $GENESIS_FILE is not the live network's genesis file (expected sha256 $GENESIS_SHA256)."
    exit 1
fi

# Cleanup previous state
rm -rf nhb-data
rm -f validator.keystore

# Prepare Hot Validator Architecture
export NHB_ENV="prod"

# The shipped configuration enables JWT authentication on the RPC and reads its
# secret from NHB_RPC_JWT_SECRET; the node refuses to start without one. Use the
# caller's value or make a fresh one. It is never printed.
if [ -z "${NHB_RPC_JWT_SECRET:-}" ]; then
    NHB_RPC_JWT_SECRET=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
fi
export NHB_RPC_JWT_SECRET

echo "Generating new Hot Validator Key..."
# --force: a wallet.key left by an earlier run is copied to wallet.key.bak-<time>
# before it is replaced (generate-key refuses to overwrite a key otherwise).
HOT_ADDRESS=$(./bin/nhb-cli generate-key --force | grep -oE 'nhb1[a-zA-Z0-9]+' | head -n 1)

if [ -z "$HOT_ADDRESS" ]; then
    echo "Failed to generate Hot Address!"
    exit 1
fi
echo "[SUCCESS] Generated Hot Validator: $HOT_ADDRESS"

# The key generated above is not a genesis validator (the genesis is used
# unmodified, see the check before the cleanup step): it is registered on chain
# like any other new validator.

# Provide the node with an encrypted keystore (converted from the raw wallet.key)
cat << 'EOF' > convert_key.go
package main

import (
	"fmt"
	"os"
	"nhbchain/crypto"
)

func main() {
	keyBytes, err := os.ReadFile("wallet.key")
	if err != nil { panic(err) }
	
	privKey, err := crypto.PrivateKeyFromBytes(keyBytes)
	if err != nil { panic(err) }
	
	pass := os.Getenv("NHB_VALIDATOR_PASS")
	if err := crypto.SaveToKeystore("validator.keystore", privKey, pass); err != nil {
		panic(err)
	}
	// Read the keystore back with the passphrase and compare the address, so the plaintext key
	// is never removed on the strength of a file that cannot be opened.
	reloaded, err := crypto.LoadFromKeystore("validator.keystore", pass)
	if err != nil { panic(err) }
	if reloaded.PubKey().Address().String() != privKey.PubKey().Address().String() {
		panic("the keystore read back holds a different key")
	}
	fmt.Println("Successfully converted wallet.key to encrypted validator.keystore and read it back")
}
EOF
if ! go run convert_key.go; then
    echo "Error: the keystore could not be written and read back; wallet.key is left in place."
    exit 1
fi

# The plaintext key and the converter are not needed any more: remove them (shredded where
# shred exists) so no plaintext copy of the validator key stays on this disk (PL-EXT-126). The
# key now lives in validator.keystore, encrypted with NHB_VALIDATOR_PASS; to sign with it, for
# example to register the validator, set NHB_KEYSTORE_PASSPHRASE to that passphrase and give
# nhb-cli the keystore path instead of a key file.
for f in wallet.key convert_key.go; do
    if [ -e "$f" ]; then
        shred -u "$f" 2>/dev/null || rm -f "$f"
    fi
done
# Copies of keys of earlier runs (wallet.key.bak-<time>, made by generate-key --force) are NOT
# deleted here: an earlier key may still stake on the network. They are plaintext, so say so.
for f in wallet.key.bak-*; do
    if [ -e "$f" ]; then
        echo "WARNING: $f is a plaintext validator key from an earlier run. If its validator is retired, shred it; if not, move it to encrypted storage."
    fi
done

# Expose RPC and P2P for web front ends and External Nodes
sed -i 's/RPCAllowInsecure = false/RPCAllowInsecure = true/g' config.toml
sed -i 's/RPCAddress = "127.0.0.1:8080"/RPCAddress = "127.0.0.1:8545"/g' config.toml
sed -i 's/ListenAddress = "127.0.0.1:6001"/ListenAddress = "0.0.0.0:6001"/g' config.toml

# Remove dummy DNS seeds so the Genesis node isn't blocked waiting for them
sed -i 's/Seeds = \["nhb1seed.*\]/Seeds = \[\]/g' config.toml


# Boot the node
nohup ./bin/nhb --config config.toml > node.log 2>&1 &
sleep 5
cat node.log

# Confirm the node came up on the live chain identity.
NODE_CHAIN_ID=""
# net_info is an operator-only method: it needs a token with the operator role,
# signed with the node's own secret. The secret reaches the CLI on stdin.
RPC_TOKEN=$(printf '%s' "$NHB_RPC_JWT_SECRET" | ./bin/nhb-cli rpc-token --secret-stdin --role operator --ttl 30m)
for _ in $(seq 1 30); do
    NODE_CHAIN_ID=$(curl -fsS -m 5 http://127.0.0.1:8545/ -X POST -H 'Content-Type: application/json' \
      -H "Authorization: Bearer ${RPC_TOKEN}" \
      -d '{"jsonrpc":"2.0","id":1,"method":"net_info","params":[]}' 2>/dev/null | grep -o '"chainId":[0-9]*' | head -1 | cut -d: -f2)
    [ -n "$NODE_CHAIN_ID" ] && break
    sleep 2
done
if [ "$NODE_CHAIN_ID" != "$LIVE_CHAIN_ID" ]; then
    echo "Error: the node reports chain id '${NODE_CHAIN_ID:-unknown}', expected $LIVE_CHAIN_ID. Check node.log."
    exit 1
fi
echo "[SUCCESS] Node is running on chain id $NODE_CHAIN_ID"

