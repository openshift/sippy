#!/bin/bash

set -euo pipefail

script_dir=$(cd "$(dirname "$0")" && pwd)
test_dir=$(mktemp -d)
trap 'rm -rf "$test_dir"' EXIT
mkdir "$test_dir/bin"

cat > "$test_dir/bin/oc" <<'STUB'
#!/bin/bash
case "$*" in
  '-n sippy-e2e port-forward pod/postg1 '*)
    echo 'Forwarding PostgreSQL port'
    echo 'lost connection to pod' >&2
    ;;
  '-n sippy-e2e --request-timeout=10s logs postg1 -c postgres --timestamps')
    echo '2026-01-01T00:00:00Z PostgreSQL stopped'
    ;;
  '-n sippy-e2e --request-timeout=10s logs postg1 -c postgres --timestamps --previous')
    echo 'previous container not found' >&2
    exit 1
    ;;
  '-n sippy-e2e --request-timeout=10s get pod postg1 -o jsonpath='*)
    echo '{"containerStatuses":[{"state":{"terminated":{"reason":"OOMKilled"}}}]}'
    ;;
  '-n sippy-e2e --request-timeout=10s get events --sort-by=.lastTimestamp')
    echo 'Killing postg1'
    ;;
  '-n sippy-e2e delete pod sippy-server '*) touch "$ARTIFACT_DIR/coverage-teardown" ;;
esac
STUB

cat > "$test_dir/bin/curl" <<'STUB'
#!/bin/bash
echo '[]'
STUB

cat > "$test_dir/bin/gotestsum" <<'STUB'
#!/bin/bash
for ((attempt=0; attempt<100; attempt++)); do
  if grep -qx 'lost connection to pod' "$ARTIFACT_DIR/postgres-port-forward.log" 2>/dev/null; then
    exit "$FAKE_TEST_EXIT"
  fi
  sleep 0.02
done
exit 99
STUB
chmod +x "$test_dir"/bin/*

for test_status in 0 23; do
  artifacts="$test_dir/artifacts-$test_status"
  mkdir "$artifacts"
  echo 'setup log' > "$artifacts/postgres.log"
  actual_status=0
  PATH="$test_dir/bin:$PATH" KUBECTL_CMD=oc ARTIFACT_DIR="$artifacts" FAKE_TEST_EXIT="$test_status" \
    SIPPY_IMAGE=example.test/sippy GCS_CRED="$test_dir/unused" \
    bash "$script_dir/sippy-e2e-sippy-e2e-test-commands.sh" > "$test_dir/test-$test_status.log" 2>&1 || actual_status=$?

  if [[ "$actual_status" != "$test_status" ]]; then
    echo "Expected exit $test_status, got $actual_status" >&2
    exit 1
  fi
  grep -qx 'setup log' "$artifacts/postgres.log"
  grep -qx 'Forwarding PostgreSQL port' "$artifacts/postgres-port-forward.log"
  grep -qx 'lost connection to pod' "$artifacts/postgres-port-forward.log"
  if (( test_status == 0 )); then
    [[ -f "$artifacts/coverage-teardown" && ! -e "$artifacts/postgres-e2e.log" ]]
  else
    grep -qx '2026-01-01T00:00:00Z PostgreSQL stopped' "$artifacts/postgres-e2e.log"
    grep -qx 'previous container not found' "$artifacts/postgres-e2e-previous.log"
    grep -q 'OOMKilled' "$artifacts/postgres-e2e-status.log"
    grep -qx 'Killing postg1' "$artifacts/postgres-e2e-events.log"
    [[ ! -e "$artifacts/coverage-teardown" ]]
  fi
done

echo 'PostgreSQL e2e diagnostics regression tests passed'
