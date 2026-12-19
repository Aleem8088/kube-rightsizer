package analyze

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Aleem8088/kube-rightsizer/internal/prom"
	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
)

func TestQueries(t *testing.T) {
	if got, want := CPUQuery("shop", `cluster="prod"`, 5*time.Minute),
		`max by (namespace, pod, container) (rate(container_cpu_usage_seconds_total{namespace="shop",container!="",container!="POD",cluster="prod"}[5m]))`; got != want {
		t.Errorf("cpu query:\n got %s\nwant %s", got, want)
	}
	if got, want := MemoryQuery("shop", "", 90*time.Second),
		`max by (namespace, pod, container) (max_over_time(container_memory_working_set_bytes{namespace="shop",container!="",container!="POD"}[90s]))`; got != want {
		t.Errorf("memory query:\n got %s\nwant %s", got, want)
	}
}

func TestFmtDur(t *testing.T) {
	for d, want := range map[time.Duration]string{
		7 * 24 * time.Hour: "1w", 24 * time.Hour: "1d", 5 * time.Minute: "5m", 90 * time.Minute: "1h30m", 0: "0s",
	} {
		if got := fmtDur(d); got != want {
			t.Errorf("fmtDur(%s) = %s, want %s", d, got, want)
		}
	}
}

// staticFetcher returns canned series and records the time range asked for.
type staticFetcher struct {
	cpu, mem   []prom.Series
	start, end time.Time
}

func (f *staticFetcher) RangeQuery(_ context.Context, q string, start, end time.Time, _ time.Duration) ([]prom.Series, []string, error) {
	f.start, f.end = start, end
	if strings.Contains(q, "cpu") {
		return f.cpu, []string{"some warning"}, nil
	}
	return f.mem, nil, nil
}

func ramp(start time.Time, n int, v float64) []prom.Sample {
	s := make([]prom.Sample, n)
	for i := range s {
		s[i] = prom.Sample{T: start.Add(time.Duration(i) * time.Minute), V: v}
	}
	return s
}

// Two pods of the same StatefulSet that each cover half the window are
// pooled: together they give full coverage and the span of the whole hour.
func TestRunPoolsReplicas(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC)
	start := now.Truncate(time.Minute).Add(-time.Hour)
	mid := start.Add(30 * time.Minute)
	f := &staticFetcher{
		cpu: []prom.Series{
			{Namespace: "db", Pod: "pg-0", Container: "pg", Samples: ramp(start, 30, 0.2)},
			{Namespace: "db", Pod: "pg-1", Container: "pg", Samples: ramp(mid, 31, 0.4)},
			{Namespace: "db", Pod: "other-0", Container: "x", Samples: ramp(start, 61, 9)},
		},
		mem: []prom.Series{
			{Namespace: "db", Pod: "pg-0", Container: "pg", Samples: ramp(start, 30, 200*recommend.Mi)},
			{Namespace: "db", Pod: "pg-1", Container: "pg", Samples: ramp(mid, 31, 300*recommend.Mi)},
		},
	}
	two := int32(2)
	cs := fake.NewClientset(&appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: "db"},
		Spec: appsv1.StatefulSetSpec{Replicas: &two, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "pg",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi"),
			}},
		}}}}},
	})
	p := recommend.DefaultPolicy()
	p.Lookback, p.Step, p.MinDataSpan = time.Hour, time.Minute, 30*time.Minute
	rep, err := Run(context.Background(), cs, f, Settings{Policy: p, Pricing: recommend.DefaultPricing(), RateWindow: 2 * time.Minute, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if !f.start.Equal(start) || !f.end.Equal(now.Truncate(time.Minute)) {
		t.Errorf("range = %s..%s, want aligned to the step", f.start, f.end)
	}
	c := rep.Workloads[0].Containers[0]
	if c.Status != "resize" || c.Confidence != "high" || c.CoveragePct != 100 || c.DataSpan != "1h" {
		t.Errorf("container = %+v", c)
	}
	// p95 of 30 x 0.2 and 31 x 0.4 is 0.4 cores -> 460m; peak memory 300Mi -> 360Mi.
	if c.Recommended.Requests.CPU != "460m" || c.Recommended.Requests.Memory != "360Mi" {
		t.Errorf("recommended = %+v", c.Recommended.Requests)
	}
	if len(rep.Warnings) != 1 || rep.Warnings[0] != "prometheus: some warning" {
		t.Errorf("warnings = %v", rep.Warnings)
	}
}

func TestRunRejectsBadSettings(t *testing.T) {
	cs := fake.NewClientset()
	p := recommend.DefaultPolicy()
	if _, err := Run(context.Background(), cs, &staticFetcher{}, Settings{Policy: p, Pricing: recommend.DefaultPricing()}); err == nil {
		t.Error("zero rate window should be rejected")
	}
	p.CPUPercentile = 0
	if _, err := Run(context.Background(), cs, &staticFetcher{}, Settings{Policy: p, Pricing: recommend.DefaultPricing(), RateWindow: time.Minute}); err == nil {
		t.Error("invalid policy should be rejected")
	}
	rep, err := Run(context.Background(), cs, &staticFetcher{}, Settings{Policy: recommend.DefaultPolicy(), Pricing: recommend.DefaultPricing(), RateWindow: time.Minute})
	if err != nil || rep.Workloads == nil || len(rep.Workloads) != 0 {
		t.Errorf("empty cluster: %v %v", rep, err)
	}
}
