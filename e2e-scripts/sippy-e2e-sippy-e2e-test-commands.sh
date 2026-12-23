#!/bin/bash

set -x

function cleanup() {
  echo "Cleaning up port forward"
  pf_job=$(jobs -p)
  kill ${pf_job} && wait
  echo "Port forward is cleaned up"
}
trap cleanup EXIT

function collect_postgres_diagnostics() {
  echo "Saving PostgreSQL failure diagnostics to ${ARTIFACT_DIR}"
  local -a postgres_kubectl=("${KUBECTL_CMD}" -n sippy-e2e --request-timeout=10s)
  "${postgres_kubectl[@]}" logs postg1 -c postgres --timestamps > "${ARTIFACT_DIR}/postgres-e2e.log" 2>&1 || true
  "${postgres_kubectl[@]}" logs postg1 -c postgres --timestamps --previous > "${ARTIFACT_DIR}/postgres-e2e-previous.log" 2>&1 || true
  "${postgres_kubectl[@]}" get pod postg1 -o jsonpath='{.status}{"\n"}' > "${ARTIFACT_DIR}/postgres-e2e-status.log" 2>&1 || true
  "${postgres_kubectl[@]}" get events --sort-by='.lastTimestamp' > "${ARTIFACT_DIR}/postgres-e2e-events.log" 2>&1 || true
}

# In Prow CI, SIPPY_IMAGE variable is defined in the sippy-e2e-ref.yaml file as a
# dependency so that the pipeline:sippy image (containing the sippy binary)
# will be available to start the sippy-load and sippy-server pods.
# When running locally, the user has to define SIPPY_IMAGE.
echo "The sippy CI image: ${SIPPY_IMAGE}"

# The GCS_CRED allows us to pull artifacts from GCS when importing prow jobs.
# Redefine GCS_CRED to use your own.
GCS_CRED="${GCS_CRED:=/var/run/sippy-bigquery-job-importer/gcs-sa}"
echo "The GCS cred is: ${GCS_CRED}"

# If you're using Openshift, we use oc, if you're using plain Kubernetes,
# we use kubectl.
#
KUBECTL_CMD="${KUBECTL_CMD:=oc}"
echo "The kubectl command is: ${KUBECTL_CMD}"

# Get the gcs credentials out to the cluster-pool cluster.
# These credentials are in vault and maintained by the TRT team (e.g. for updates and rotations).
# See https://vault.ci.openshift.org/ui/vault/secrets/kv/show/selfservice/technical-release-team/sippy-ci-gcs-read-sa
#
${KUBECTL_CMD} create secret generic gcs-cred --from-file gcs-cred=$GCS_CRED -n sippy-e2e

# Launch the sippy api server pod with coverage instrumentation.
cat << END | ${KUBECTL_CMD} apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: sippy-server
  namespace: sippy-e2e
  labels:
    app: sippy-server
spec:
  containers:
  - name: sippy-server
    image: ${SIPPY_IMAGE}
    imagePullPolicy: ${SIPPY_IMAGE_PULL_POLICY:-Always}
    ports:
    - name: www
      containerPort: 8080
      protocol: TCP
    - name: metrics
      containerPort: 12112
      protocol: TCP
    readinessProbe:
      exec:
        command:
        - echo
        - "Wait for a short time"
    resources:
      limits:
        memory: 8Gi
    terminationMessagePath: /dev/termination-log
    terminationMessagePolicy: File
    command:
    - /bin/sippy-cover
    args:
    - serve
    - --listen
    - ":8080"
    - --listen-metrics
    -  ":12112"
    - --database-dsn=postgresql://postgres:password@postgres.sippy-e2e.svc.cluster.local:5432/postgres
    - --redis-url=redis://redis.sippy-e2e.svc.cluster.local:6379
    - --google-service-account-credential-file
    - /tmp/secrets/gcs-cred
    - --log-level
    - debug
    - --enable-write-endpoints
    - --mode
    - ocp
    - --views
    - ./config/seed-views.yaml
    - --data-provider
    - postgres
    # Must match TrustedDelegator and SecondTrustedDelegator in test/e2e/util.
    - --trusted-delegator
    - system:serviceaccount:sippy-e2e:sippy-mcp
    - --trusted-delegator
    - sippy-e2e-second-delegator
    env:
    - name: GCS_SA_JSON_PATH
      value: /tmp/secrets/gcs-cred
    - name: GOCOVERDIR
      value: /tmp/coverage
    volumeMounts:
    - mountPath: /tmp/secrets
      name: gcs-cred
      readOnly: true
    - mountPath: /tmp/coverage
      name: coverage
  imagePullSecrets:
  - name: regcred
  volumes:
    - name: gcs-cred
      secret:
        secretName: gcs-cred
    - name: coverage
      persistentVolumeClaim:
        claimName: sippy-coverage
  dnsPolicy: ClusterFirst
  restartPolicy: Always
  schedulerName: default-scheduler
  securityContext: {}
  terminationGracePeriodSeconds: 30
END

# The basic readiness probe will give us at least 10 seconds before declaring the pod as ready.
echo "Waiting for sippy api server pod to be Ready ..."
set +e
${KUBECTL_CMD} -n sippy-e2e wait --for=condition=Ready pod/sippy-server --timeout=600s
server_retVal=$?
set -e

${KUBECTL_CMD} -n sippy-e2e get pod -o wide
${KUBECTL_CMD} -n sippy-e2e logs sippy-server > ${ARTIFACT_DIR}/sippy-server.log 2>&1

if [ ${server_retVal} -ne 0 ]; then
  echo
  echo "=== SIPPY SERVER FAILURE DIAGNOSTICS ==="
  ${KUBECTL_CMD} -n sippy-e2e describe pod/sippy-server
  echo "=== Namespace events ==="
  ${KUBECTL_CMD} -n sippy-e2e get events --sort-by='.lastTimestamp'
  echo "=== END SIPPY SERVER FAILURE DIAGNOSTICS ==="
  echo
  echo "ERROR: sippy-server pod never became Ready (timed out after 600s)"
  exit 1
fi

echo "Setup services and port forwarding for the sippy api server ..."

export SIPPY_ENDPOINT="127.0.0.1"

# Random port between 18000 and 18500 so we don't collide with other test jobs
SIPPY_API_PORT=$((RANDOM % 501 + 18000))
export SIPPY_API_PORT

# Create the Kubernetes service for the sippy-server pod
# Setup port forward for random port to get to the sippy-server pod
${KUBECTL_CMD} -n sippy-e2e expose pod sippy-server
${KUBECTL_CMD} -n sippy-e2e port-forward pod/sippy-server ${SIPPY_API_PORT}:8080 &

# Random port for postgres as well, between 18500 and 19000
# Direct postgres access is used for some e2e test to seed data and cleanup things we don't expose on the api,
# and to test gorm mappings.
SIPPY_PSQL_PORT=$((RANDOM % 501 + 18500))
export SIPPY_PSQL_PORT
export SIPPY_E2E_DSN="postgresql://postgres:password@localhost:${SIPPY_PSQL_PORT}/postgres"
echo $SIPPY_E2E_DSN
${KUBECTL_CMD} -n sippy-e2e expose pod postg1
${KUBECTL_CMD} -n sippy-e2e port-forward pod/postg1 ${SIPPY_PSQL_PORT}:5432 > "${ARTIFACT_DIR}/postgres-port-forward.log" 2>&1 &

# Random port for redis as well, between 19000 and 19500
# Direct redis access is used for e2e tests to manipulate cache during testing.
SIPPY_REDIS_PORT=$((RANDOM % 501 + 19000))
export SIPPY_REDIS_PORT
export REDIS_URL="redis://localhost:${SIPPY_REDIS_PORT}"
echo $REDIS_URL
${KUBECTL_CMD} -n sippy-e2e expose pod redis1
${KUBECTL_CMD} -n sippy-e2e port-forward pod/redis1 ${SIPPY_REDIS_PORT}:6379 &

${KUBECTL_CMD} -n sippy-e2e get svc,ep

# Wait for the sippy API to be reachable through the port-forward
echo "Waiting for sippy API to be reachable on port ${SIPPY_API_PORT}..."
TIMEOUT=120
ELAPSED=0
while [ $ELAPSED -lt $TIMEOUT ]; do
    if curl -s "http://localhost:${SIPPY_API_PORT}/api/health" > /dev/null 2>&1; then
        echo "Sippy API is ready after ${ELAPSED}s"
        break
    fi
    sleep 2
    ELAPSED=$((ELAPSED + 2))
done
if [ $ELAPSED -ge $TIMEOUT ]; then
    echo "ERROR: Timed out waiting for sippy API after ${TIMEOUT}s"
    exit 1
fi

# Prime the component readiness cache so triage tests can find cached reports
echo "Priming component readiness cache..."
VIEWS=$(curl -sf "http://localhost:${SIPPY_API_PORT}/api/component_readiness/views") || { echo "Failed to fetch views"; exit 1; }
for VIEW in $(echo "$VIEWS" | grep -o '"name":"[^"]*"' | cut -d'"' -f4); do
    echo "  Priming cache for view: $VIEW"
    curl -sf "http://localhost:${SIPPY_API_PORT}/api/component_readiness?view=$VIEW" > /dev/null || { echo "Failed to prime cache for view: $VIEW"; exit 1; }
done
echo "Cache priming complete"

# only 1 in parallel, some tests will clash if run at the same time
gotestsum --junitfile "${ARTIFACT_DIR}/junit_e2e.xml" -- ./test/e2e/... -v -p 1 -coverprofile="${ARTIFACT_DIR}/e2e-test-coverage.out" -coverpkg=./pkg/...,./cmd/... || {
  TEST_EXIT=$?
  collect_postgres_diagnostics
  exit "${TEST_EXIT}"
}

# Collect coverage data. Coverage counters are flushed when the server exits.
# Pod deletion sends SIGTERM during graceful termination (terminationGracePeriodSeconds: 30),
# so we just delete the pod directly — no need for a separate exec kill.
echo "Stopping sippy-server to flush coverage data..."
${KUBECTL_CMD} -n sippy-e2e delete pod sippy-server --wait=true --timeout=60s || true

# Launch a minimal helper pod to access the coverage PVC.
cat << END | ${KUBECTL_CMD} apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: coverage-helper
  namespace: sippy-e2e
spec:
  containers:
  - name: helper
    image: ${SIPPY_IMAGE}
    command: ["sleep", "300"]
    volumeMounts:
    - mountPath: /tmp/coverage
      name: coverage
      readOnly: true
  imagePullSecrets:
  - name: regcred
  volumes:
  - name: coverage
    persistentVolumeClaim:
      claimName: sippy-coverage
  restartPolicy: Never
END

${KUBECTL_CMD} -n sippy-e2e wait --for=condition=Ready pod/coverage-helper --timeout=60s

COVDIR=$(mktemp -d)
${KUBECTL_CMD} -n sippy-e2e cp coverage-helper:/tmp/coverage "${COVDIR}" -c helper || true

if find "${COVDIR}" -name 'covcounters.*' -print -quit 2>/dev/null | grep -q .; then
    echo "Generating coverage report..."
    go tool covdata percent -i="${COVDIR}"
    go tool covdata textfmt -i="${COVDIR}" -o="${ARTIFACT_DIR}/e2e-coverage.out"
    # Merge test binary coverage (from -coverprofile) into server binary coverage
    if [ -f "${ARTIFACT_DIR}/e2e-test-coverage.out" ]; then
        echo "Merging test binary coverage into server coverage..."
        tail -n +2 "${ARTIFACT_DIR}/e2e-test-coverage.out" >> "${ARTIFACT_DIR}/e2e-coverage.out"
        rm -f "${ARTIFACT_DIR}/e2e-test-coverage.out"
    fi
    go tool cover -html="${ARTIFACT_DIR}/e2e-coverage.out" -o="${ARTIFACT_DIR}/e2e-coverage.html"
    echo "Coverage report written to ${ARTIFACT_DIR}/e2e-coverage.html"
else
    echo "WARNING: No coverage data found"
fi
rm -rf "${COVDIR}"

${KUBECTL_CMD} -n sippy-e2e delete secret regcred || true
