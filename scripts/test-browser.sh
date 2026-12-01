#!/usr/bin/env bash
set -euo pipefail
mkdir -p e2e/fixture-logs
export FINTRACK_CI=1 DATABASE_TEST_URL='postgres://fintrack:fintrack@127.0.0.1:55432/fintrack?sslmode=disable'
(cd server && go test -c -tags=browser -o /tmp/fintrack-browser.test .)
/tmp/fintrack-browser.test -test.run '^TestBrowserHarness$' -test.timeout 12m >e2e/fixture-logs/api.log 2>&1 &
api=$!
node e2e/serve.mjs >e2e/fixture-logs/web.log 2>&1 &
web=$!
edge=
trap 'kill "$api" "$web" ${edge:+"$edge"} 2>/dev/null || true; wait "$api" 2>/dev/null || true' EXIT
if [[ "${FINTRACK_INGESTION_E2E:-}" == 1 ]]; then
  deno run --allow-net=127.0.0.1:54321,127.0.0.1:8089 e2e/ingestion-edge.ts >e2e/fixture-logs/ingestion-edge.log 2>&1 &
  edge=$!
fi
ready=false
for i in $(seq 1 60);do
 if curl --fail --silent http://127.0.0.1:5173/readyz >/dev/null;then ready=true;break;fi
 sleep 1
done
$ready
if [[ "${FINTRACK_INGESTION_E2E:-}" == 1 ]]; then
  npm --prefix e2e test -- ingestion.spec.mjs
else
  npm --prefix e2e test
fi
