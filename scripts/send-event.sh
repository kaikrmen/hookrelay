#!/usr/bin/env bash
# Signs a JSON payload and sends it to the relay.
# Usage: SOURCE_SECRET=whsec_... scripts/send-event.sh <relay url> <source> <event id> <json>
set -euo pipefail

url=$1 source=$2 id=$3 body=$4
timestamp=$(date +%s)
key=$(printf %s "${SOURCE_SECRET#whsec_}" | base64 -d | od -An -v -tx1 | tr -d ' \n')
signature=$(printf '%s.%s.%s' "$id" "$timestamp" "$body" |
  openssl dgst -sha256 -mac HMAC -macopt "hexkey:$key" -binary | base64)

curl --silent --show-error --write-out '%{http_code}\n' "$url/v1/sources/$source/events" \
  -H 'Content-Type: application/json' \
  -H "Webhook-Id: $id" \
  -H "Webhook-Timestamp: $timestamp" \
  -H "Webhook-Signature: v1,$signature" \
  --data-binary "$body"
