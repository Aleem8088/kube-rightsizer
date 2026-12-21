# kube-rightsizer: turning Prometheus history into request sizes you can paste

Your cluster already records how much CPU and memory every container really uses. kube-rightsizer reads that history and tells you what the requests should be.

![How kube-rightsizer works](img/how-it-works.svg)

*The animated diagram loops every 16 seconds. A GIF copy for sharing is in [`img/how-it-works.gif`](img/how-it-works.gif).*

I built this tool from scratch to practise the FinOps side of SRE work. It has been run against a kind cluster with sample workloads and in unit tests, not against a production fleet. Every number in this post comes from that sample data, from the README, or from the repository's CI history.

## In one minute

- kube-rightsizer is a Go CLI. It lists Deployments, StatefulSets and DaemonSets from the Kubernetes API. It reads cAdvisor CPU and memory usage for those workloads from Prometheus.
- For every container it pools the samples from all replicas. Then it applies a fixed recipe: percentile, headroom, floor, round up, tolerance band. That gives a recommended request, plus a limit derived from it.
- Each recommendation gets a confidence level (`high`, `medium` or `low`) based on how much of the lookback window had data.
- It prices requests × replicas at a flat per-vCPU-hour and per-GiB-hour rate, so you get an estimated monthly saving.
- Output can be a table, JSON, a Markdown PR comment, kustomize patches or `kubectl set resources` commands. The tool itself never changes the cluster.
- With `--fail-over-pct` it becomes a CI gate. It exits with code `3` when something is too far over-provisioned.

## The problem

The scheduler reserves a pod's requests on a node, so requests are what you pay for. Usage is not. In most teams, requests get copied from a template or set high "to be safe", and nobody goes back to check them.

Here is a concrete case from the sample workloads I use in the end-to-end test. A Deployment called `overprovisioned-api` runs 2 replicas, each asking for `500m` CPU and `256Mi` memory. It also has an HPA that targets 80% CPU utilisation. In the kind run, the busiest replica's p95 CPU was `18.2m` and its memory peak was `1.1Mi`. So almost all of the reservation sits idle, and you are paying for it.

The data needed to see this is already in Prometheus: `container_cpu_usage_seconds_total` and `container_memory_working_set_bytes`. Turning it into a number you can paste into a manifest still takes a lot of steps:

- write the PromQL
- pick percentiles
- decide on headroom
- map pod names back to their controller
- do the arithmetic for every container

Most people do it once, in a spreadsheet, and never again. I wanted one command that does all of it, explains how it got each number, and says how much it trusts the result.

## How it works, step by step

The numbers below match the badges in the diagram.

### 1. List workloads

The CLI lists Deployments, StatefulSets and DaemonSets, optionally filtered by namespace, label selector and kind. For every regular container it reads the requests and limits.

It also lists two more things:

- **ReplicaSets.** These give each Deployment's `pod-template-hash` values, which step 3 needs.
- **HorizontalPodAutoscalers.** If an HPA targets a workload, the tool notes it.

Everything uses one verb, `list`. The ClusterRole in `deploy/kubernetes/rbac.yaml` grants nothing else. If the tool is not allowed to read HPAs, that is a warning, not a crash.

### 2. Query usage

For each namespace that has workloads, the tool runs two Prometheus range queries over the lookback window:

- **CPU:** a `rate()` over `--rate-window`.
- **Memory:** `max_over_time` of the working set over one step.

Both are grouped with `max by (namespace, pod, container)`.

The defaults are a 7-day lookback at a 5-minute step. The Prometheus client refuses any query that would go over Prometheus' limit of 11,000 points per series, and tells you to raise `--step`.

### 3. Match and pool

Each series has a pod name. The tool maps that name back to its workload with three patterns:

- `<deploy>-<rs-hash>-xxxxx` for Deployments
- `<sts>-N` for StatefulSets
- `<ds>-xxxxx` for DaemonSets

All samples for the same container name across every replica go into one pool. The tool also counts how many distinct evaluation timestamps had data, and how long the span was between the first and last sample.

### 4. Recommend

This is the core, and it lives in a package with no Kubernetes or Prometheus dependencies (`internal/recommend`). For each container, in this order:

| Step | CPU (default) | Memory (default) |
|---|---|---|
| Percentile of pooled samples | p95 | peak (p100) |
| Add headroom | +15% | +20% |
| Clamp to a floor | 10m | 32Mi |
| Round up | to 5m | to 4Mi |
| Tolerance | keep current if within 10% | same |

Limits come from the new request:

- **CPU limit, default `keep`.** The existing limit stays. It is raised only if it would end up below the new request.
- **Memory limit, default `request`.** The limit is set equal to the request.

In the sample run, `overprovisioned-api` CPU went from p95 `18.2m`, plus 15%, rounded up to 5m, to `25m`. Memory went from a `1.1Mi` peak, plus 20%, to a value still under the `32Mi` floor, so it was clamped to `32Mi`. That is the bar shrinking inside the red card in the diagram.

### 5. Confidence

Before recommending anything, the tool checks whether it has enough data:

- **No samples at all:** the status is `no-data`.
- **Only CPU or only memory, or a span shorter than `--min-data` (24h by default):** the status is `insufficient-data`, and there is no recommendation.

Otherwise, confidence comes from coverage: the share of expected evaluation timestamps that had at least one sample.

- `high` from 75%
- `medium` from 40%
- `low` below that

All four containers in the sample run came out `high`.

### 6. Cost estimate

The cost model is deliberately simple:

```
monthly cost = (vCPU requested x price per vCPU-hour + GiB requested x price per GiB-hour)
               x replicas x hours per month
```

The default prices are placeholders: 0.03 per vCPU-hour, 0.004 per GiB-hour and 730 hours. Every output labels the figure as an estimate.

With those placeholders, the sample run estimated these monthly savings:

| Workload | Estimated saving (USD/month) |
|---|--:|
| `overprovisioned-api` | 22.08 |
| `cache` | 4.43 |
| `node-agent` | 2.06 |

In total, the requests went from 30.79 to 2.21 USD a month, a saving of 28.58. That is the counter in the green card.

### 7. Render

The same report can come out in five formats:

- **`table`** for a terminal.
- **`json`** for scripts.
- **`markdown`** for a PR comment.
- **`kustomize`** strategic-merge patches you can drop into an overlay.
- **`kubectl`** a shell script of `kubectl set resources` commands.

Patches and commands are text for a person or a pull request to review. The tool only has `list` permission, so it could not apply them even if it tried.

### 8. CI gate

`--fail-over-pct` and `--fail-under-pct` turn the report into a pass/fail check. The percentage is `(current - recommended) / current` on the request.

Only containers with at least `--fail-min-confidence` (default `medium`) count. Missing data therefore never fails a build on its own.

The end-to-end test checks both branches against the same cluster:

- **`--fail-over-pct 50`** exits with code `3` and lists 5 breaches. The first is `demo/deployment/overprovisioned-api api: cpu request over-provisioned by 95.0% (limit 50%)`.
- **`--fail-over-pct 99.9`** has to exit `0`.

Those two runs are the orange and green paths at the bottom of the diagram.

## Under the hood

### The order of operations is the whole design

Most of the thinking in this project is in about ten lines of `internal/recommend/recommend.go`:

```go
	cpu := roundUp(math.Max(cpuObs*(1+p.CPUHeadroom), float64(p.MinCPUMilli)), p.CPUStepMilli)
	mem := roundUp(math.Max(memObs*(1+p.MemoryHeadroom), float64(p.MinMemoryBytes)), p.MemoryStepBytes)
	if cpuObs*(1+p.CPUHeadroom) < float64(p.MinCPUMilli) {
		r.Notes = append(r.Notes, "cpu request clamped to the minimum floor")
	}
	if memObs*(1+p.MemoryHeadroom) < float64(p.MinMemoryBytes) {
		r.Notes = append(r.Notes, "memory request clamped to the minimum floor")
	}
	cpu = withinTolerance(cur.Requests.CPUMilli, cpu, p.Tolerance)
	mem = withinTolerance(cur.Requests.MemoryBytes, mem, p.Tolerance)
```

The order is: headroom, then the floor, then rounding, then tolerance.

- **Headroom before the floor.** A tiny observed value never gets headroom stacked on top of an already-generous minimum.
- **Rounding after the floor.** The result is always a clean multiple of 5m or 4Mi.
- **Tolerance last.** It compares the final, rounded number with what is in the manifest today, which is the comparison a human would make.

If the change is within 10%, the current value is kept. Without that band, every run would suggest small changes, and every change is a rollout.

The default percentiles are different on purpose: p95 for CPU and the peak for memory. CPU is compressible, so going over the request means contention or throttling, not a crash. Memory is not compressible: being below the working-set peak can mean an OOM kill. If you accept that risk, p99 memory is one flag away (`--memory-percentile 99`).

The trade-off is that the tool is conservative on memory. A container with one big spike in seven days will be sized for that spike.

Each floor clamp adds a note to the output. That is why the sample table has eight notes: idle busybox containers hit the floors almost everywhere.

### Pod names, not owner references

Prometheus remembers pods that the API server has already forgotten: earlier rollouts, rescheduled pods, a StatefulSet replica that moved. If I matched pods to workloads with owner references, I would have to look each pod up in the API, and the history from old pods would be lost. So the tool matches on names instead. For Deployments it uses the real ReplicaSet hashes when it has them (`internal/kube/discover.go`):

```go
// deploymentPattern matches "<name>-<pod-template-hash>-<5 chars>". When the
// ReplicaSet hashes are known they are matched exactly, which avoids a
// Deployment called "web" claiming pods of one called "web-api"; otherwise a
// generic hash shape is used.
func deploymentPattern(name string, hashes []string) *regexp.Regexp {
	hashExpr := `[a-z0-9]{1,10}`
	if len(hashes) > 0 {
		...
		hashExpr = "(?:" + strings.Join(quoted, "|") + ")"
	}
	return regexp.MustCompile("^" + regexp.QuoteMeta(name) + "-" + hashExpr + `-[a-z0-9]{5}$`)
}
```

With the exact hashes, a Deployment only claims pods from its own ReplicaSets, current and retained, as far back as `revisionHistoryLimit`. `TestOwnsPod` in `internal/kube/discover_test.go` pins this down:

- `web-7c9d8b6f4-x2k9p` and an older `web-5f6b7c8d9-abcde` belong to `web`.
- `web-api-6d5c4b3a2-qwert` does not belong to `web`.
- `web-zzzzzzzzz-abcde`, which has an unknown hash, is rejected.

A separate test checks that the generic fallback still keeps `web` and `web-api` apart. Listing ReplicaSets costs one extra API call per namespace.

The trade-off is that pods created by custom controllers or operators, which don't follow these naming conventions, are not recognised. The README lists this as a limitation.

### `max`, not `sum`, in the PromQL

From `internal/analyze/analyze.go`:

```go
// CPUQuery is the PromQL used for CPU usage in cores. max() rather than
// sum() de-duplicates the same container scraped by more than one job.
func CPUQuery(namespace, extra string, rateWindow time.Duration) string {
	return fmt.Sprintf(`max by (namespace, pod, container) (rate(container_cpu_usage_seconds_total{%s}[%s]))`,
		matchers(namespace, extra), promDuration(rateWindow))
}

// MemoryQuery is the PromQL used for memory usage in bytes. The working set
// is what the kubelet uses for eviction and what the OOM killer acts on.
// max_over_time over one step keeps short spikes between evaluation points.
func MemoryQuery(namespace, extra string, step time.Duration) string {
	return fmt.Sprintf(`max by (namespace, pod, container) (max_over_time(container_memory_working_set_bytes{%s}[%s]))`,
		matchers(namespace, extra), promDuration(step))
}
```

Two decisions are packed into these two functions:

- **`max` instead of `sum`.** If the same container is scraped by two jobs, `sum` would double its usage. `max` gives the right answer both for duplicates and for the normal single-series case.
- **`max_over_time` for memory.** A range query only samples at each step. Without `max_over_time`, a memory spike that happened between two 5-minute steps would be invisible, and memory is the resource where missing a spike hurts.

CPU has the opposite issue, and I have not solved it. The rate over `--rate-window` averages out bursts shorter than that window.

### A gate that can't be failed by missing data

From `internal/cli/cli.go`:

```go
	for _, w := range rep.Workloads {
		for _, c := range w.Containers {
			if recommend.Confidence(c.Confidence).Rank() < minConf.Rank() {
				continue
			}
```

A CI gate that fails because Prometheus was down for a day, or because a workload was deployed an hour ago, would get turned off within a week. So:

- Containers with `no-data` or `insufficient-data` have confidence `none` and never count.
- By default, `low` confidence does not count either.
- The percentages are `null` in JSON when there is no current request to compare against.

The exit codes are kept distinct (`0` ok, `1` runtime error, `2` usage error, `3` threshold breached). That way a pipeline can tell "the cluster is over-provisioned" apart from "the tool could not reach Prometheus".

## How I tested it

I counted these from the source and took the coverage figures from CI. There is no Go toolchain on the machine I wrote this post on, so I did not re-run them locally for the post.

**Unit and integration tests.** There are 42 Go test functions across 6 packages, all run by `go test -race -count=1 ./...` in CI.

| Package | What it covers | Test functions |
|---|---|--:|
| `internal/recommend` | Percentiles, rounding, every limit mode, confidence, insufficient data and the cost formula. `TestCompute` alone has 14 table-driven cases with expected values worked out by hand in comments. | 10 |
| `internal/cli` | Integration-style. The real Prometheus client talks to an `httptest` fake Prometheus, and the Kubernetes side is client-go's fake clientset. Checks JSON output, every format, gate exit codes, token handling and flag validation. | 10 |
| `internal/kube` | All three kinds, HPA detection, filters, pod-name matching including `web` vs `web-api`, and HPA permission errors being a warning. | 7 |
| `internal/report` | Golden files for all five output formats (`internal/report/testdata`), plus a check that the kustomize patch is a valid strategic merge. | 7 |
| `internal/prom` | Against an `httptest` server: bearer token and User-Agent headers, NaN/Inf filtering, API errors and the 11,000-point limit. | 4 |
| `internal/analyze` | Query strings and replica pooling. | 4 |

In the last green CI run before this post ([run 50503397303](https://github.com/Aleem8088/kube-rightsizer/actions/runs/50503397303), 2026-12-19), total statement coverage was **90.3%**:

| Package | Coverage |
|---|--:|
| `report` | 95.4% |
| `recommend` | 93.8% |
| `analyze` | 91.8% |
| `cli` | 89.5% |
| `kube` | 83.9% |
| `prom` | 83.3% |

**Static checks in CI:**

- golangci-lint v2 (with gosec, revive, errorlint, gocritic and others)
- `go vet`
- `go mod tidy -diff`
- `govulncheck`

**End-to-end on kind** (`test/e2e/run.sh`, the `e2e` job, 8m24s in that run). The script:

1. Installs a small Prometheus that scrapes the kubelet's cAdvisor endpoint, and deploys the sample workloads.
2. Waits about five minutes for history.
3. Runs the binary in every output format.
4. Asserts on the JSON: statuses, lower requests, positive saving, and the HPA note.
5. Checks that `--fail-over-pct 50` exits 3 and that `--fail-over-pct 99.9` passes.
6. Builds the generated kustomize patches against the original manifests and does a server-side dry run.
7. Runs the distroless image in-cluster as a Job created from the CronJob.
8. Applies the generated `kubectl` commands and checks that the Deployment's CPU request really changed.

The example output in the README and in this post is copied from that job's artifact.

**GoReleaser snapshot** in CI builds all binaries and both image architectures, then checks that the image runs and is non-root.

Locally, the same suite runs with `make test`, `make lint` and `make e2e`. The e2e target needs kind, kubectl, jq and docker. There are also `make docker-test` and `make docker-lint` for machines without Go.

## What broke along the way

Two real CI failures, both on the same push. The commit was `Force LF line endings` ([run 50447457024](https://github.com/Aleem8088/kube-rightsizer/actions/runs/50447457024)).

**govulncheck found a reachable vulnerability.** It reported GO-2026-7052:

- found in `golang.org/x/net@v0.63.0` and in the standard library's `net/http/internal/http2` at go1.27
- fixed in `v0.64.0` and go1.27.5

The call paths went through my Prometheus client's `headerRoundTripper.RoundTrip` into the HTTP/2 transport. The fix (commit `ae9a474`) bumped `golang.org/x/net` to v0.64.0 and pinned `toolchain go1.27.5` in `go.mod`.

The lesson: a pinned Go version in `go.mod` is part of your dependency surface too. govulncheck checks the standard library, not just modules.

**The GoReleaser snapshot couldn't build the image.** Docker buildx failed with `index annotations not supported for single platform export`. My `.goreleaser.yaml` put OCI annotations on both the `index` and the `manifest`. A snapshot build loads one platform at a time into the local Docker, and a single-platform export has no index to annotate. The same commit scoped the annotations to `manifest:` only, with a comment explaining why.

The real release path, which pushes a multi-arch index to ghcr.io, has still never run. No version has been tagged yet. The README says so.

## Limitations and what I'd do next

These are the limits I know about, all listed in the README:

- **HPAs.** HPA-managed workloads are priced at the current `spec.replicas`. The tool flags them, because lowering the CPU request also changes what a utilisation-based HPA considers "80%". It does not model the new replica count.
- **CPU bursts and throttling.** CPU is measured as a rate over `--rate-window`, so short bursts are averaged out. CFS throttling is not considered.
- **OOM kills.** These are not considered either. A container that was OOM-killed at its limit will look like it "peaked" at the limit.
- **Unsupported workloads.** Init containers, native sidecars, CronJobs, Jobs and bare pods are skipped. So are pods from custom controllers with non-standard names.
- **Pricing.** It is a flat per-vCPU and per-GiB rate: no node pools, spot capacity, committed-use discounts or GPUs.
- **Scale.** It has only been exercised on kind and in unit tests, not on a large cluster.

What I'd do next, in order:

1. Read `container_cpu_cfs_throttled_periods_total` and restart and OOM counts. A container that is being throttled or killed today shouldn't get a smaller recommendation because of a percentile.
2. Estimate the HPA's new replica count, so the saving for autoscaled workloads isn't overstated.
3. Tag a first release, so the CronJob in `deploy/kubernetes` works without building the image yourself.

## Try it yourself

You need a cluster with Prometheus scraping cAdvisor (kube-prometheus-stack does this out of the box) and a kubeconfig:

```sh
go install github.com/Aleem8088/kube-rightsizer/cmd/kube-rightsizer@latest

kubectl -n monitoring port-forward svc/prometheus-operated 9090 &

# Table for the last 7 days, all namespaces except kube-system
kube-rightsizer --prometheus-url http://localhost:9090 --exclude-namespace kube-system

# CI: fail if anything with at least medium confidence is >60% over-provisioned
kube-rightsizer --prometheus-url "$PROM_URL" --fail-over-pct 60 -o markdown > report.md
```

If you don't have a cluster with history, `make e2e` builds everything and runs it against kind with the sample workloads in about six minutes. It needs kind, kubectl, jq and docker.

## Glossary

- **Request:** the CPU and memory a container asks the scheduler to reserve on a node. The scheduler packs pods by requests, so requests are what drive node count and cost.
- **Limit:** the most a container may use. Going over the CPU limit throttles it. Going over the memory limit gets it OOM-killed.
- **cAdvisor:** the container monitoring component inside the kubelet. It exposes per-container CPU and memory metrics that Prometheus scrapes.
- **Working set:** the memory figure the kubelet uses for eviction decisions. It is roughly the memory that can't easily be reclaimed.
- **Range query (`query_range`):** a Prometheus API call that evaluates an expression at every step between a start and an end time, and returns a time series.
- **Percentile (p95):** the value below which 95% of samples fall. p100 is the maximum, or peak.
- **Headroom:** extra capacity added on top of observed usage, so normal variation doesn't hit the request.
- **HPA (HorizontalPodAutoscaler):** scales a workload's replica count. With a CPU utilisation target, utilisation is measured against the request, so changing the request changes scaling.
- **pod-template-hash:** the label a Deployment puts on each ReplicaSet and its pods. It is the middle part of a Deployment pod's name.
- **Exit code:** the number a process returns when it ends. CI systems treat anything other than `0` as a failure. This tool uses `3` specifically for "threshold breached".
