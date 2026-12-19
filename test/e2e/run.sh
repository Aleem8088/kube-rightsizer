#!/usr/bin/env bash
# End-to-end test on kind:
#   1. a small Prometheus scraping kubelet/cAdvisor + over-provisioned workloads
#   2. wait until Prometheus has a few minutes of history
#   3. run kube-rightsizer from the host (kubeconfig auth) in every output format
#      and assert on the JSON, the CI exit code and the generated patches
#   4. run the container image in-cluster as a Job (service-account auth)
#   5. apply the generated kubectl commands and check the cluster changed
#
# Inputs (env): KIND_CLUSTER, BIN (path to the binary), IMAGE (local image tag),
# OUT (directory for captured output), WAIT_SECONDS (history to collect).
set -euo pipefail

KIND_CLUSTER="${KIND_CLUSTER:-rightsizer-e2e}"
BIN="${BIN:-bin/kube-rightsizer}"
IMAGE="${IMAGE:-kube-rightsizer:dev}"
OUT="${OUT:-test/e2e/out}"
WAIT_SECONDS="${WAIT_SECONDS:-330}"
PROM_PORT="${PROM_PORT:-19090}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

log() { printf '\n==> %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

mkdir -p "$OUT"

if ! kind get clusters 2>/dev/null | grep -qx "$KIND_CLUSTER"; then
  log "creating kind cluster $KIND_CLUSTER"
  kind create cluster --name "$KIND_CLUSTER" --wait 120s
fi
kubectl config use-context "kind-$KIND_CLUSTER" >/dev/null
log "loading $IMAGE into kind"
kind load docker-image "$IMAGE" --name "$KIND_CLUSTER"

log "deploying Prometheus and sample workloads"
kubectl apply -f "$HERE/prometheus.yaml" -f "$HERE/workloads.yaml"
kubectl -n monitoring rollout status deploy/prometheus --timeout=180s
kubectl -n demo rollout status deploy/overprovisioned-api --timeout=180s
kubectl -n demo rollout status deploy/rightsized-worker --timeout=180s
kubectl -n demo rollout status sts/cache --timeout=180s
kubectl -n demo rollout status ds/node-agent --timeout=180s

kubectl -n monitoring port-forward svc/prometheus "$PROM_PORT:9090" >"$OUT/port-forward.log" 2>&1 &
PF_PID=$!
trap 'kill $PF_PID 2>/dev/null || true' EXIT
PROM="http://127.0.0.1:$PROM_PORT"
for _ in $(seq 1 30); do
  curl -fsS "$PROM/-/ready" >/dev/null 2>&1 && break
  sleep 2
done

log "waiting for demo pods to show up in Prometheus"
first_seen=""
for _ in $(seq 1 60); do
  n=$(curl -fsS "$PROM/api/v1/query" --data-urlencode 'query=count(container_memory_working_set_bytes{namespace="demo",container!=""})' \
      | jq -r '.data.result[0].value[1] // "0"')
  if [ "$n" -ge 5 ]; then first_seen=$(date +%s); break; fi
  sleep 5
done
[ -n "$first_seen" ] || fail "Prometheus never saw the demo containers"
log "collecting ${WAIT_SECONDS}s of history"
while [ $(( $(date +%s) - first_seen )) -lt "$WAIT_SECONDS" ]; do sleep 15; done

ARGS=(--prometheus-url "$PROM" --namespace demo --lookback 6m --step 15s --rate-window 1m --min-data 4m)

log "kube-rightsizer -o table"
"$BIN" "${ARGS[@]}" -o table | tee "$OUT/table.txt"
"$BIN" "${ARGS[@]}" -o json >"$OUT/report.json"
"$BIN" "${ARGS[@]}" -o markdown >"$OUT/report.md"
"$BIN" "${ARGS[@]}" -o kustomize >"$OUT/patches.yaml"
"$BIN" "${ARGS[@]}" -o kubectl >"$OUT/resize.sh"

log "asserting on the JSON report"
container() { jq -e --arg k "$1" --arg n "$2" '.workloads[] | select(.kind == $k and .name == $n) | .containers[0]' "$OUT/report.json"; }
api=$(container Deployment overprovisioned-api) || fail "overprovisioned-api missing from report"
echo "$api" | jq .
[ "$(echo "$api" | jq -r .status)" = resize ] || fail "overprovisioned-api should be resized"
[ "$(echo "$api" | jq -r .confidence)" != none ] || fail "overprovisioned-api should have a confidence level"
[ "$(echo "$api" | jq -r .recommended.requests.cpuMillicores)" -lt 500 ] || fail "cpu request should go below 500m"
[ "$(echo "$api" | jq -r .recommended.requests.memoryBytes)" -lt $((256 * 1024 * 1024)) ] || fail "memory request should go below 256Mi"
echo "$api" | jq -e '.monthlySavingEstimate > 0' >/dev/null || fail "saving should be positive"
echo "$api" | jq -e '.notes | any(test("HPA overprovisioned-api"))' >/dev/null || fail "HPA note missing"
[ "$(container StatefulSet cache | jq -r .status)" = resize ] || fail "statefulset cache should be resized"
[ "$(container DaemonSet node-agent | jq -r .status)" = resize ] || fail "daemonset node-agent should be resized"
[ "$(container Deployment rightsized-worker | jq -r .status)" = ok ] || fail "rightsized-worker should be ok"
jq -e '.summary.monthlySavingEstimate > 0 and (.pricing.note | test("Estimate"))' "$OUT/report.json" >/dev/null || fail "summary"

log "CI gate: --fail-over-pct 50 must exit 3"
set +e
"$BIN" "${ARGS[@]}" -o json --fail-over-pct 50 >/dev/null 2>"$OUT/gate.txt"
code=$?
set -e
cat "$OUT/gate.txt"
[ "$code" -eq 3 ] || fail "expected exit code 3 from the gate, got $code"
"$BIN" "${ARGS[@]}" -o json --fail-over-pct 99.9 >/dev/null || fail "gate at 99.9% should pass"

log "kustomize patches build against the original manifests"
kdir="$OUT/kustomize"
mkdir -p "$kdir"
cp "$HERE/workloads.yaml" "$kdir/workloads.yaml"
cp "$OUT/patches.yaml" "$kdir/patches.yaml"
cat >"$kdir/kustomization.yaml" <<'EOF'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - workloads.yaml
patches:
  - path: patches.yaml
EOF
kubectl kustomize "$kdir" >"$OUT/kustomized.yaml"
api_cpu=$(echo "$api" | jq -r .recommended.requests.cpu)
grep -q "cpu: $api_cpu" "$OUT/kustomized.yaml" || fail "kustomized output lacks cpu: $api_cpu"
kubectl apply --dry-run=server -f "$OUT/kustomized.yaml" >/dev/null || fail "server-side dry run of patched manifests failed"

log "in-cluster run (service account, distroless image)"
kubectl apply -k "$HERE/incluster"
kubectl -n kube-rightsizer delete job e2e --ignore-not-found
kubectl -n kube-rightsizer create job e2e --from=cronjob/kube-rightsizer
kubectl -n kube-rightsizer wait --for=condition=complete job/e2e --timeout=120s || {
  kubectl -n kube-rightsizer logs job/e2e || true
  fail "in-cluster job did not complete"
}
kubectl -n kube-rightsizer logs job/e2e | tee "$OUT/incluster.md"
grep -q "overprovisioned-api" "$OUT/incluster.md" || fail "in-cluster report lacks overprovisioned-api"

log "applying the generated kubectl commands"
cat "$OUT/resize.sh"
sh "$OUT/resize.sh"
kubectl -n demo rollout status deploy/overprovisioned-api --timeout=180s
got=$(kubectl -n demo get deploy overprovisioned-api -o jsonpath='{.spec.template.spec.containers[0].resources.requests.cpu}')
[ "$got" = "$api_cpu" ] || fail "deployment cpu request is $got, want $api_cpu"

log "e2e passed"
