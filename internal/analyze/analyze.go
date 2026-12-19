// Package analyze joins workloads from the Kubernetes API with usage from
// Prometheus and produces a report.
package analyze

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"k8s.io/client-go/kubernetes"

	"github.com/Aleem8088/kube-rightsizer/internal/kube"
	"github.com/Aleem8088/kube-rightsizer/internal/prom"
	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
	"github.com/Aleem8088/kube-rightsizer/internal/report"
)

// Fetcher runs Prometheus range queries. *prom.Client implements it.
type Fetcher interface {
	RangeQuery(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]prom.Series, []string, error)
}

// Settings configures one analysis run.
type Settings struct {
	Policy        recommend.Policy
	Pricing       recommend.Pricing
	RateWindow    time.Duration
	ExtraSelector string // extra PromQL label matchers, e.g. cluster="prod"
	Discover      kube.Options
	Now           time.Time
}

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

func matchers(namespace, extra string) string {
	m := fmt.Sprintf(`namespace=%q,container!="",container!="POD"`, namespace)
	if extra = strings.TrimSpace(extra); extra != "" {
		m += "," + extra
	}
	return m
}

func promDuration(d time.Duration) string {
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}

type containerKey struct {
	workload  int
	container string
}

type accumulator struct {
	cpu, mem   []float64
	timestamps map[int64]struct{}
	first      time.Time
	last       time.Time
}

func (a *accumulator) add(samples []prom.Sample, into *[]float64) {
	if a.timestamps == nil {
		a.timestamps = map[int64]struct{}{}
	}
	for _, s := range samples {
		*into = append(*into, s.V)
		a.timestamps[s.T.Unix()] = struct{}{}
		if a.first.IsZero() || s.T.Before(a.first) {
			a.first = s.T
		}
		if s.T.After(a.last) {
			a.last = s.T
		}
	}
}

func (a *accumulator) usage() recommend.Usage {
	if a == nil {
		return recommend.Usage{}
	}
	return recommend.Usage{CPUCores: a.cpu, MemoryBytes: a.mem, Timestamps: len(a.timestamps), Span: a.last.Sub(a.first)}
}

// Run discovers workloads, fetches usage for each namespace that has any,
// and computes recommendations.
func Run(ctx context.Context, cs kubernetes.Interface, f Fetcher, s Settings) (*report.Report, error) {
	if err := s.Policy.Validate(); err != nil {
		return nil, err
	}
	if err := s.Pricing.Validate(); err != nil {
		return nil, err
	}
	if s.RateWindow <= 0 {
		return nil, fmt.Errorf("rate window must be positive")
	}
	now := s.Now
	if now.IsZero() {
		now = time.Now()
	}
	end := now.Truncate(s.Policy.Step)
	start := end.Add(-s.Policy.Lookback)

	workloads, warnings, err := kube.Discover(ctx, cs, s.Discover)
	if err != nil {
		return nil, err
	}

	byNamespace := map[string][]int{}
	var namespaces []string
	for i, w := range workloads {
		if _, ok := byNamespace[w.Namespace]; !ok {
			namespaces = append(namespaces, w.Namespace)
		}
		byNamespace[w.Namespace] = append(byNamespace[w.Namespace], i)
	}
	sort.Strings(namespaces)

	acc := map[containerKey]*accumulator{}
	for _, ns := range namespaces {
		for _, q := range []struct {
			query string
			cpu   bool
		}{
			{CPUQuery(ns, s.ExtraSelector, s.RateWindow), true},
			{MemoryQuery(ns, s.ExtraSelector, s.Policy.Step), false},
		} {
			series, warn, err := f.RangeQuery(ctx, q.query, start, end, s.Policy.Step)
			if err != nil {
				return nil, err
			}
			for _, w := range warn {
				warnings = append(warnings, "prometheus: "+w)
			}
			for _, sr := range series {
				idx, ok := owner(workloads, byNamespace[ns], sr.Pod)
				if !ok {
					continue
				}
				k := containerKey{workload: idx, container: sr.Container}
				a := acc[k]
				if a == nil {
					a = &accumulator{}
					acc[k] = a
				}
				if q.cpu {
					a.add(sr.Samples, &a.cpu)
				} else {
					a.add(sr.Samples, &a.mem)
				}
			}
		}
	}

	rep := &report.Report{
		GeneratedAt: now.UTC(),
		Window: report.Window{
			Start: start.UTC(), End: end.UTC(),
			Lookback: fmtDur(s.Policy.Lookback), Step: fmtDur(s.Policy.Step), RateWindow: fmtDur(s.RateWindow),
		},
		Policy:   policySummary(s.Policy),
		Pricing:  report.Pricing{VCPUHour: s.Pricing.VCPUHour, GiBHour: s.Pricing.GiBHour, HoursPerMonth: s.Pricing.HoursPerMonth, Currency: s.Pricing.Currency, Note: report.EstimateNote},
		Warnings: warnings,
	}
	for i, w := range workloads {
		rw := &report.Workload{Kind: string(w.Kind), Namespace: w.Namespace, Name: w.Name, Replicas: w.Replicas, HPA: w.HPA}
		for _, c := range w.Containers {
			res := recommend.Compute(s.Policy, c.Current, acc[containerKey{workload: i, container: c.Name}].usage())
			rc := &report.Container{
				Name:             c.Name,
				Status:           string(res.Status),
				Confidence:       string(res.Confidence),
				CoveragePct:      math.Round(res.Coverage*1000) / 10,
				DataSpan:         fmtDur(res.Span),
				Samples:          res.Samples,
				Current:          report.ResourceSet{Requests: report.NewQuantities(c.Current.Requests), Limits: report.NewQuantities(c.Current.Limits)},
				Recommended:      report.ResourceSet{Requests: report.NewQuantities(res.Requests), Limits: report.NewQuantities(res.Limits)},
				OverProvisionPct: report.NewPct(res.OverCPU, res.OverMemory),
				Notes:            res.Notes,
			}
			if res.Status == recommend.StatusResize || res.Status == recommend.StatusOK {
				rc.Observed = &report.Observed{CPUMillicores: math.Round(res.ObservedCPUMilli*10) / 10, MemoryBytes: math.Round(res.ObservedMemoryBytes)}
				rc.MonthlySavingEstimate = round2(s.Pricing.MonthlySaving(c.Current.Requests, res.Requests, w.Replicas))
				rep.Summary.CurrentMonthlyCostEstimate += s.Pricing.MonthlyCost(c.Current.Requests, w.Replicas)
				rep.Summary.RecommendedMonthlyCostEstimate += s.Pricing.MonthlyCost(res.Requests, w.Replicas)
				if w.HPA != "" && res.Status == recommend.StatusResize && res.Requests.CPUMilli != c.Current.Requests.CPUMilli {
					rc.Notes = append(rc.Notes, fmt.Sprintf("HPA %s targets this workload: changing the CPU request changes utilisation-based scaling", w.HPA))
				}
			}
			switch res.Status {
			case recommend.StatusResize:
				rep.Summary.Resize++
			case recommend.StatusOK:
				rep.Summary.OK++
			case recommend.StatusInsufficient:
				rep.Summary.InsufficientData++
			case recommend.StatusNoData:
				rep.Summary.NoData++
			}
			rep.Summary.Containers++
			rw.Containers = append(rw.Containers, rc)
		}
		rep.Workloads = append(rep.Workloads, rw)
	}
	rep.Summary.Workloads = len(rep.Workloads)
	rep.Summary.CurrentMonthlyCostEstimate = round2(rep.Summary.CurrentMonthlyCostEstimate)
	rep.Summary.RecommendedMonthlyCostEstimate = round2(rep.Summary.RecommendedMonthlyCostEstimate)
	rep.Summary.MonthlySavingEstimate = round2(rep.Summary.CurrentMonthlyCostEstimate - rep.Summary.RecommendedMonthlyCostEstimate)
	if rep.Workloads == nil {
		rep.Workloads = []*report.Workload{}
	}
	return rep, nil
}

// owner finds the first workload (in discovery order) whose pod pattern
// matches the pod name.
func owner(ws []kube.Workload, candidates []int, pod string) (int, bool) {
	for _, i := range candidates {
		if ws[i].OwnsPod(pod) {
			return i, true
		}
	}
	return 0, false
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// fmtDur renders durations the way Prometheus users write them (7d, 5m, 1h30m).
func fmtDur(d time.Duration) string { return model.Duration(d.Round(time.Second)).String() }

func policySummary(p recommend.Policy) report.Policy {
	return report.Policy{
		CPUPercentile:     p.CPUPercentile,
		MemoryPercentile:  p.MemoryPercentile,
		CPUHeadroomPct:    math.Round(p.CPUHeadroom*1000) / 10,
		MemoryHeadroomPct: math.Round(p.MemoryHeadroom*1000) / 10,
		MinCPU:            report.FormatCPU(p.MinCPUMilli),
		MinMemory:         report.FormatMemory(p.MinMemoryBytes),
		TolerancePct:      math.Round(p.Tolerance*1000) / 10,
		CPULimit:          string(p.CPULimit),
		MemoryLimit:       string(p.MemoryLimit),
		MinData:           fmtDur(p.MinDataSpan),
	}
}
