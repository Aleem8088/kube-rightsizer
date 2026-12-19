# kube-rightsizer

[![ci](https://github.com/Aleem8088/kube-rightsizer/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aleem8088/kube-rightsizer/actions/workflows/ci.yml)

A command-line tool in Go that reads container CPU and memory usage from
Prometheus, compares it with the requests and limits of every Deployment,
StatefulSet and DaemonSet, and recommends right-sized values with an estimated
monthly saving. It can print a table, JSON, a Markdown PR comment, kustomize
patches or `kubectl set resources` commands, and it can fail a CI job when
something is too far over-provisioned.

I built it from scratch to practise the FinOps side of SRE work. It has been
run against a kind cluster with sample workloads, not against a production
fleet, so treat the defaults as a reasonable starting point rather than
battle-tested truth.

## The problem

Requests are what the scheduler reserves, so they are what you pay for.
Teams usually copy them from a template or guess high "to be safe", and nobody
goes back to check. The data to check is already in Prometheus
(cAdvisor's `container_cpu_usage_seconds_total` and
`container_memory_working_set_bytes`), but turning it into a number you can
paste into a manifest means writing the same PromQL, picking percentiles,
deciding on headroom, mapping pods back to their controller and doing the
maths by hand. This tool does that in one command and is explicit about how
it got each number and how much it trusts it.

## How it works

```mermaid
flowchart LR
    subgraph cluster[Kubernetes cluster]
        API[API server]
        KL[kubelet / cAdvisor]
    end
    P[(Prometheus)]
    KL -- scrape --> P

    subgraph tool[kube-rightsizer]
        D[discover<br/>Deployments, StatefulSets,<br/>DaemonSets, ReplicaSets, HPAs]
        Q[range queries<br/>per namespace]
        M[match pods to workloads<br/>pool samples per container]
        R[recommend<br/>percentile, headroom, floor,<br/>rounding, tolerance, limits]
        C[cost estimate<br/>vCPU-hour, GiB-hour]
        O[render<br/>table, json, markdown,<br/>kustomize, kubectl]
        G{CI gate}
    end

    API -- list --> D
    P -- query_range --> Q
    D --> M
    Q --> M --> R --> C --> O --> G
    G -- exit 0 / 3 --> CI[CI job]
```

1. **Discover.** It lists Deployments, StatefulSets and DaemonSets (optionally
   filtered by namespace, label selector and kind) and reads requests and
   limits for every regular container. For Deployments it also lists the
   ReplicaSets they own to learn their `pod-template-hash` values, and it
   notes any HPA that targets the workload.
2. **Query.** For each namespace it runs two range queries over the lookback
   window:
   - CPU: `max by (namespace, pod, container) (rate(container_cpu_usage_seconds_total{...}[rate-window]))`
   - Memory: `max by (namespace, pod, container) (max_over_time(container_memory_working_set_bytes{...}[step]))`
3. **Match.** Each pod name is matched to its controller by name pattern
   (`<deploy>-<rs-hash>-xxxxx`, `<sts>-N`, `<ds>-xxxxx`). Names rather than
   owner references, because the history includes pods that no longer exist.
   Samples from all replicas of a container are pooled, so the percentile is
   "per replica".
4. **Recommend.** See the next section.
5. **Estimate and render.** Savings are priced on requests multiplied by replicas.

## The recommendation maths

For each container, in this order:

| Step | CPU (default) | Memory (default) |
|---|---|---|
| Percentile of pooled samples | p95 (`--cpu-percentile`) | peak, i.e. p100 (`--memory-percentile`, use 99 for p99) |
| Add headroom | +15% (`--cpu-headroom-pct`) | +20% (`--memory-headroom-pct`) |
| Clamp to a floor | never below 10m (`--min-cpu`) | never below 32Mi (`--min-memory`) |
| Round up | to a multiple of 5m | to a multiple of 4Mi |
| Tolerance | keep the current request if the change is within 10% (`--tolerance-pct`) | same |

Limits are then derived from the new request:

- `--cpu-limit keep` (default): keep the existing CPU limit; raise it to the
  new request if it would end up below it. No limit stays no limit.
  `unset` recommends removing it; `request` sets limit = request.
- `--memory-limit request` (default): limit = request, because memory is not
  compressible and a limit far above the request just hides OOM risk.
  `keep` and `unset` behave as above.

Percentages for the CI gate are `(current - recommended) / current` on the
request. Positive means over-provisioned, negative under-provisioned. They are
`null` when there is no current request to compare against.

### Data sufficiency and confidence

- No samples at all: status `no-data`, current values are echoed back.
- Only CPU or only memory, or less than `--min-data` (default 24h) between the
  first and last sample: status `insufficient-data`, no recommendation.
- Otherwise the confidence comes from coverage, the share of expected
  evaluation timestamps in the window that had at least one sample:
  `high` from 75%, `medium` from 40%, `low` below that.

A container whose values already match the recommendation is `ok`; anything
else that has a recommendation is `resize`.

### Cost estimate

```
monthly cost = (vCPU requested x price per vCPU-hour + GiB requested x price per GiB-hour)
               x replicas x hours per month
```

Defaults are 0.03 per vCPU-hour, 0.004 per GiB-hour and 730 hours. They are
placeholders in the rough range of on-demand general-purpose VMs, not a quote
for any provider, so set `--price-vcpu-hour` and `--price-gib-hour` to your
own numbers. Every output labels the figure as an estimate: real bills depend
on node shapes, bin-packing, discounts and how much of a node sits idle.
DaemonSets use `status.desiredNumberScheduled` as the replica count.

## Quickstart

You need a cluster with Prometheus scraping cAdvisor (kube-prometheus-stack
does this out of the box) and either a kubeconfig or an in-cluster service
account with the read-only role in [`deploy/kubernetes/rbac.yaml`](deploy/kubernetes/rbac.yaml).

```sh
go install github.com/Aleem8088/kube-rightsizer/cmd/kube-rightsizer@latest
# or build from a clone
make build

kubectl -n monitoring port-forward svc/prometheus-operated 9090 &

# Table for the last 7 days, all namespaces except kube-system
kube-rightsizer --prometheus-url http://localhost:9090 --exclude-namespace kube-system

# Markdown for a PR comment, only one team's workloads
kube-rightsizer --prometheus-url http://localhost:9090 --selector team=payments -o markdown

# Patches you can drop into a kustomize overlay
kube-rightsizer --prometheus-url http://localhost:9090 --namespace shop -o kustomize > rightsizing-patches.yaml

# CI: fail if anything with at least medium confidence is >60% over-provisioned
kube-rightsizer --prometheus-url "$PROM_URL" --fail-over-pct 60 -o markdown > report.md
```

If Prometheus needs a token, put it in a file and pass `--prometheus-token-file`,
or export `PROMETHEUS_BEARER_TOKEN`. The tool deliberately does not accept the
token as a flag value. `--prometheus-ca-file` and
`--prometheus-insecure-skip-verify` cover private CAs and lab clusters.

To run it in the cluster on a schedule, `kubectl apply -k deploy/kubernetes`
creates the namespace, service account, read-only ClusterRole and a weekly
CronJob that writes a Markdown report to its logs.

Exit codes: `0` ok, `1` runtime error (API or Prometheus unreachable, bad
query), `2` usage error, `3` CI threshold breached (`--fail-over-pct`,
`--fail-under-pct`). Only containers with at least `--fail-min-confidence`
(default `medium`) count towards the gate, so missing data never fails a build
on its own.

Run `kube-rightsizer --help` for every flag.

## How it is tested

- **Unit tests, table-driven** (`internal/recommend`): percentile
  interpolation, rounding, floors, headroom, tolerance, every limit mode,
  confidence grading, insufficient data and the cost formula. Expected values
  are worked out by hand in the test comments.
- **Kubernetes discovery** (`internal/kube`) against client-go's fake
  clientset: all three kinds, nil replicas, DaemonSet replica counts, HPA
  detection, namespace/selector/kind filters, pod-name matching including the
  `web` vs `web-api` prefix case, and RBAC failures on HPAs being a warning
  rather than a crash.
- **Prometheus client** (`internal/prom`) against an `httptest` server:
  bearer token and User-Agent headers, NaN/Inf filtering, API errors, and the
  11,000-points-per-series limit.
- **Integration-style CLI tests** (`internal/cli`): the real `prom.Client`
  talks to an `httptest` fake Prometheus that generates series for the
  requested range, and the Kubernetes side is the fake clientset. They check
  the JSON report, every output format, the exit codes of the CI gate, token
  handling and flag validation.
- **Golden files** (`internal/report/testdata`) for every output format.
  Regenerate with `go test ./internal/report -update`.
- **golangci-lint** v2 with gosec, revive, errorlint, gocritic and others
  (`.golangci.yml`), plus `go vet`, `go mod tidy -diff` and `govulncheck` in CI.
- **End-to-end on kind** (`test/e2e/run.sh`, the `e2e` CI job): installs a
  small Prometheus that scrapes the kubelet's cAdvisor endpoint, deploys
  over-provisioned sample workloads (a Deployment with an HPA, a StatefulSet,
  a DaemonSet and one already right-sized Deployment), waits about five minutes
  for history, then:
  - runs the binary from outside the cluster in every output format and
    asserts on the JSON (statuses, lower requests, positive saving, HPA note),
  - checks that `--fail-over-pct 50` exits 3,
  - builds the generated kustomize patches against the original manifests and
    does a server-side dry run of the result,
  - runs the distroless image inside the cluster as a Job from the CronJob in
    `deploy/kubernetes` (in-cluster auth, read-only RBAC),
  - applies the generated `kubectl set resources` commands and checks the
    Deployment really changed.
- **GoReleaser snapshot** in CI builds all binaries and both image
  architectures, then checks the image runs and is non-root.

```sh
make test   # go test -race ./...
make lint   # golangci-lint run
make e2e    # needs kind, kubectl, jq, docker; ~6 minutes
```

## Design decisions and trade-offs

- **Requests, not usage, drive cost.** The scheduler reserves requests, so
  that is what the estimate prices. Limits do not reserve anything and are not
  priced.
- **p95 CPU but peak memory by default.** CPU is compressible: exceeding the
  request means contention or throttling, not a crash. Memory is not: being
  under the working-set peak can mean an OOM kill. p99 memory is one flag away
  for people who accept that risk.
- **Pooled replicas.** Samples from every replica go into one distribution.
  This sizes the typical replica rather than the average of the fleet, and it
  copes with pods coming and going during the window.
- **Pod names over owner references.** Prometheus remembers pods the API has
  forgotten. Using the ReplicaSet hashes keeps Deployment matching precise
  without losing history from old rollouts (up to `revisionHistoryLimit`).
- **`max` instead of `sum` in PromQL.** If the same container is scraped by two
  jobs, `sum` would double it. `max` is right for both duplicates and the
  normal single-series case.
- **`max_over_time` for memory.** Range queries sample at each step; without
  it a spike between two steps would be invisible.
- **Tolerance band.** Without it every run would suggest tiny changes and
  every change is a rollout.
- **Generated changes, never applied.** The tool only needs `list`. Patches
  and commands are text for a human or a PR to review.
- **Standard library `flag`.** One command does not need a CLI framework, and
  it keeps the binary and the dependency tree smaller.

## Limitations and what is not done

- HPA-managed workloads are priced at the current `spec.replicas`. The tool
  flags them, because lowering the CPU request also changes what a
  utilisation-based HPA considers "80%".
- CPU is measured as the rate over `--rate-window` at each step, so bursts
  shorter than that are averaged out. It does not look at CFS throttling.
- It does not look at OOM kills or restarts. A container that was OOM-killed
  at its limit will look like it "peaked" at the limit.
- Init containers and native sidecars (init containers with
  `restartPolicy: Always`) are skipped. CronJobs, Jobs and bare pods are not
  analysed.
- Pod-to-workload matching relies on the standard naming of the built-in
  controllers. Custom controllers or operators that create pods directly are
  not recognised.
- Very large lookbacks at fine resolution are limited by Prometheus' 11,000
  points per series. The tool tells you to raise `--step` rather than
  splitting queries.
- Pricing is a flat per-vCPU and per-GiB rate. It does not model node pools,
  spot capacity, committed-use discounts or GPUs.
- It has only been exercised on kind and in unit tests, not on a large cluster.

## Repository layout

```
cmd/kube-rightsizer/      main: signal handling, exit code
internal/cli/             flags, wiring, CI gate (+ integration tests with fakes)
internal/analyze/         PromQL, pod-to-workload matching, sample pooling
internal/recommend/       pure maths: percentiles, headroom, floors, limits, confidence, cost
internal/kube/            workload discovery, client config (kubeconfig / in-cluster)
internal/prom/            Prometheus range-query client with bearer-token auth
internal/report/          report model and the five renderers (+ golden files)
deploy/kubernetes/        read-only RBAC and a weekly CronJob
test/e2e/                 kind test: Prometheus, sample workloads, in-cluster overlay, run.sh
Dockerfile                multi-stage build from source (local and e2e image)
goreleaser.Dockerfile     release image from prebuilt binaries
.goreleaser.yaml          linux/darwin/windows binaries, multi-arch distroless image
.github/workflows/        ci.yml (lint, test, snapshot, e2e), release.yml (tags)
```

## Releases

Tagging `vX.Y.Z` runs `release.yml`: tests, then GoReleaser builds archives for
linux, darwin and windows (amd64 and arm64), pushes
`ghcr.io/aleem8088/kube-rightsizer` for linux/amd64 and linux/arm64, and
attaches a build provenance attestation for the archives.

## License

MIT, see [LICENSE](LICENSE).
