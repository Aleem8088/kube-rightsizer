# Security

## Reporting a vulnerability

Please use GitHub's private vulnerability reporting on this repository
(Security tab, "Report a vulnerability") rather than opening a public issue.
I will acknowledge reports within a week. This is a personal project, so there
is no formal SLA.

## What the tool can access

- Kubernetes: read-only `list` on Deployments, StatefulSets, DaemonSets,
  ReplicaSets and HorizontalPodAutoscalers. It never writes to the cluster. The
  `kubectl` and `kustomize` outputs are text for a human to review and apply.
  The ClusterRole in `deploy/kubernetes/rbac.yaml` grants only those verbs.
- Prometheus: range queries only. The bearer token is read from a file
  (`--prometheus-token-file`) or `$PROMETHEUS_BEARER_TOKEN`, never from a flag
  value, so it does not end up in shell history or `ps` output.

## Supply chain

- Release binaries and the container image are built by GoReleaser in GitHub
  Actions. The image is distroless (`static-debian13:nonroot`) and runs as a
  non-root user.
- GitHub Actions are pinned to commit SHAs and run with least-privilege
  `permissions`. Dependabot keeps actions, Go modules and base images current.
