package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Aleem8088/kube-rightsizer/internal/analyze"
	"github.com/Aleem8088/kube-rightsizer/internal/kube"
	"github.com/Aleem8088/kube-rightsizer/internal/prom"
	"github.com/Aleem8088/kube-rightsizer/internal/report"
)

const mi = 1 << 20

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// series is what the fake Prometheus returns for one pod/container.
type series struct {
	pod, container string
	cpu, mem       float64
}

// fakePrometheus serves /api/v1/query_range from a fixed table, generating
// one point per step across the requested range. It records the queries and
// headers it saw.
type fakePrometheus struct {
	data map[string][]series // by namespace

	mu      sync.Mutex
	queries []string
	auth    []string
}

var nsRe = regexp.MustCompile(`namespace="([^"]+)"`)

func (f *fakePrometheus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/query_range" {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	q := r.Form.Get("query")
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()

	start, _ := strconv.ParseFloat(r.Form.Get("start"), 64)
	end, _ := strconv.ParseFloat(r.Form.Get("end"), 64)
	step, _ := strconv.ParseFloat(r.Form.Get("step"), 64)
	ns := nsRe.FindStringSubmatch(q)[1]
	isCPU := strings.Contains(q, "container_cpu_usage_seconds_total")

	var result []map[string]any
	for _, s := range f.data[ns] {
		v := s.mem
		if isCPU {
			v = s.cpu
		}
		var values [][]any
		for t := start; t <= end; t += step {
			values = append(values, []any{t, strconv.FormatFloat(v, 'f', -1, 64)})
		}
		result = append(result, map[string]any{
			"metric": map[string]string{"namespace": ns, "pod": s.pod, "container": s.container},
			"values": values,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": result}})
}

func objects() []runtime.Object {
	res := func(cpu, mem, memLimit string) corev1.ResourceRequirements {
		r := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)},
		}
		if memLimit != "" {
			r.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(memLimit)}
		}
		return r
	}
	three, two := int32(3), int32(2)
	return []runtime.Object{
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: types.UID("uid-web")},
			Spec: appsv1.DeploymentSpec{Replicas: &three, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "app", Resources: res("500m", "512Mi", "1Gi")},
				{Name: "proxy", Resources: res("100m", "64Mi", "")},
			}}}},
		},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Name: "web-7c9d8b6f4", Namespace: "shop", Labels: map[string]string{"pod-template-hash": "7c9d8b6f4"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "web", UID: types.UID("uid-web"), Controller: func() *bool { b := true; return &b }()}},
		}},
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop"},
			Spec: appsv1.StatefulSetSpec{Replicas: &two, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "postgres", Resources: res("2", "4Gi", "4Gi")},
			}}}},
		},
		&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "ops"},
			Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "agent", Resources: res("50m", "128Mi", "")},
			}}}},
			Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 4},
		},
	}
}

func newFakes(t *testing.T) (*fakePrometheus, Deps) {
	t.Helper()
	fp := &fakePrometheus{data: map[string][]series{
		"shop": {
			{"web-7c9d8b6f4-aaaaa", "app", 0.1, 100 * mi},
			{"web-7c9d8b6f4-bbbbb", "app", 0.1, 90 * mi},
			{"web-7c9d8b6f4-aaaaa", "proxy", 0.09, 60 * mi},
			{"web-7c9d8b6f4-bbbbb", "proxy", 0.09, 60 * mi},
			{"db-0", "postgres", 1.5, 3 * 1024 * mi},
			{"debug-shell", "sh", 4, 4096 * mi}, // bare pod, must be ignored
		},
		// ops has no data at all: the DaemonSet is reported as no-data.
	}}
	srv := httptest.NewServer(fp)
	t.Cleanup(srv.Close)
	cs := fake.NewClientset(objects()...)
	deps := Deps{
		NewKube: func(kube.ClientOptions) (kubernetes.Interface, error) { return cs, nil },
		NewProm: func(c prom.Config) (analyze.Fetcher, error) {
			c.URL = srv.URL // ignore the flag, always talk to the fake
			return prom.New(c)
		},
		Getenv: func(k string) string {
			if k == TokenEnv {
				return "env-token"
			}
			return ""
		},
		Now: func() time.Time { return now },
	}
	return fp, deps
}

func baseArgs(extra ...string) []string {
	return append([]string{
		"--prometheus-url", "http://prometheus.invalid:9090",
		"--lookback", "1h", "--step", "1m", "--rate-window", "2m", "--min-data", "30m",
	}, extra...)
}

func run(t *testing.T, deps Deps, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, &stdout, &stderr, deps, "test")
	return code, stdout.String(), stderr.String()
}

func findContainer(t *testing.T, rep *report.Report, ref, name string) *report.Container {
	t.Helper()
	for _, w := range rep.Workloads {
		if w.Namespace+"/"+w.Ref() == ref {
			for _, c := range w.Containers {
				if c.Name == name {
					return c
				}
			}
		}
	}
	t.Fatalf("%s %s not in report", ref, name)
	return nil
}

func TestEndToEndJSON(t *testing.T) {
	fp, deps := newFakes(t)
	code, out, stderr := run(t, deps, baseArgs("-o", "json")...)
	if code != ExitOK {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
	var rep report.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}

	// Two queries (cpu, memory) per namespace that has workloads.
	if len(fp.queries) != 4 {
		t.Errorf("got %d queries, want 4: %v", len(fp.queries), fp.queries)
	}
	for _, a := range fp.auth {
		if a != "Bearer env-token" {
			t.Errorf("Authorization = %q, want the token from %s", a, TokenEnv)
		}
	}
	wantCPU := `max by (namespace, pod, container) (rate(container_cpu_usage_seconds_total{namespace="ops",container!="",container!="POD"}[2m]))`
	if fp.queries[0] != wantCPU {
		t.Errorf("cpu query = %s\nwant        %s", fp.queries[0], wantCPU)
	}

	app := findContainer(t, &rep, "shop/deployment/web", "app")
	if app.Status != "resize" || app.Confidence != "high" {
		t.Errorf("web/app status=%s confidence=%s", app.Status, app.Confidence)
	}
	// Pooled across both replicas: p95 cpu 100m -> 115m; peak memory 100Mi -> 120Mi.
	if app.Recommended.Requests.CPU != "115m" || app.Recommended.Requests.Memory != "120Mi" || app.Recommended.Limits.Memory != "120Mi" {
		t.Errorf("web/app recommended = %+v", app.Recommended)
	}
	if *app.OverProvisionPct.CPU != 77 {
		t.Errorf("web/app over cpu = %v", *app.OverProvisionPct.CPU)
	}
	// 3 replicas * (0.385 vCPU * 0.03 + 0.3828125 GiB * 0.004) * 730
	if app.MonthlySavingEstimate != 28.65 {
		t.Errorf("web/app saving = %v", app.MonthlySavingEstimate)
	}

	proxy := findContainer(t, &rep, "shop/deployment/web", "proxy")
	// cpu 90m*1.15 = 103.5 -> 105m, within 10% of 100m: kept. memory 60Mi*1.2=72Mi.
	if proxy.Recommended.Requests.CPU != "100m" || proxy.Recommended.Requests.Memory != "72Mi" {
		t.Errorf("web/proxy recommended = %+v", proxy.Recommended.Requests)
	}

	db := findContainer(t, &rep, "shop/statefulset/db", "postgres")
	// cpu 1500m*1.15 = 1725m; memory 3Gi*1.2 = 3688Mi is within 10% of 4Gi: kept.
	if db.Recommended.Requests.CPU != "1725m" || db.Recommended.Requests.Memory != "4Gi" {
		t.Errorf("db recommended = %+v", db.Recommended.Requests)
	}

	agent := findContainer(t, &rep, "ops/daemonset/agent", "agent")
	if agent.Status != "no-data" || agent.Recommended.Requests.CPU != "50m" {
		t.Errorf("agent = %+v", agent)
	}

	if rep.Summary.Resize != 3 || rep.Summary.NoData != 1 || rep.Summary.Containers != 4 || rep.Summary.Workloads != 3 {
		t.Errorf("summary = %+v", rep.Summary)
	}
	if rep.Summary.MonthlySavingEstimate <= 0 || rep.Pricing.Note == "" {
		t.Errorf("summary saving %v note %q", rep.Summary.MonthlySavingEstimate, rep.Pricing.Note)
	}
}

func TestGateExitCodes(t *testing.T) {
	_, deps := newFakes(t)
	tests := []struct {
		name string
		args []string
		want int
		msg  string
	}{
		{"over threshold breached", []string{"--fail-over-pct", "50"}, ExitThreshold, "web app: cpu request over-provisioned by 77.0%"},
		{"over threshold not breached", []string{"--fail-over-pct", "80"}, ExitOK, ""},
		{"high confidence still counts", []string{"--fail-over-pct", "50", "--fail-min-confidence", "high"}, ExitThreshold, "over-provisioned"},
		{"under threshold breached", []string{"--fail-under-pct", "10"}, ExitThreshold, "web proxy: memory request under-provisioned by 12.5%"},
		{"under threshold not breached", []string{"--fail-under-pct", "20"}, ExitOK, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := run(t, deps, baseArgs(tt.args...)...)
			if code != tt.want {
				t.Fatalf("exit %d, want %d; stderr: %s", code, tt.want, stderr)
			}
			if tt.msg != "" && !strings.Contains(stderr, tt.msg) {
				t.Errorf("stderr does not contain %q:\n%s", tt.msg, stderr)
			}
		})
	}
}

func TestGateIgnoresLowConfidence(t *testing.T) {
	pct := 90.0
	rep := &report.Report{Workloads: []*report.Workload{{Kind: "Deployment", Namespace: "a", Name: "b", Containers: []*report.Container{
		{Name: "c", Confidence: "low", OverProvisionPct: report.Pct{CPU: &pct}},
	}}}}
	if got := Gate(rep, 10, 0, "medium"); len(got) != 0 {
		t.Errorf("low confidence should not fail the gate: %v", got)
	}
	if got := Gate(rep, 10, 0, "low"); len(got) != 1 {
		t.Errorf("low confidence should fail when allowed: %v", got)
	}
}

func TestFormats(t *testing.T) {
	_, deps := newFakes(t)
	tests := []struct {
		format string
		want   []string
	}{
		{"table", []string{"NAMESPACE", "deployment/web", "500m -> 115m", "no-data", "Estimate only"}},
		{"markdown", []string{"### kube-rightsizer report", "| `shop/deployment/web` | app | 3 | 500m → 115m", "Estimated saving", "ops/daemonset/agent"}},
		{"kustomize", []string{"kind: Deployment", "name: web", "memory: 120Mi", "kind: StatefulSet", "cpu: 1725m"}},
		{"kubectl", []string{"kubectl -n shop set resources deployment/web -c app --requests=cpu=115m,memory=120Mi --limits=memory=120Mi", "statefulset/db -c postgres"}},
	}
	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			code, out, stderr := run(t, deps, baseArgs("--output", tt.format)...)
			if code != ExitOK {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("%s output missing %q:\n%s", tt.format, w, out)
				}
			}
		})
	}
}

func TestTokenFileWinsOverEnv(t *testing.T) {
	fp, deps := newFakes(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(t, deps, baseArgs("--prometheus-token-file", tokenFile)...); code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if fp.auth[0] != "Bearer file-token" {
		t.Errorf("Authorization = %q", fp.auth[0])
	}
}

func TestFilters(t *testing.T) {
	_, deps := newFakes(t)
	code, out, _ := run(t, deps, baseArgs("-o", "json", "--namespace", "shop", "--kinds", "sts")...)
	if code != ExitOK {
		t.Fatal(code)
	}
	var rep report.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Workloads) != 1 || rep.Workloads[0].Name != "db" {
		t.Errorf("workloads = %+v", rep.Workloads)
	}
}

func TestUsageErrors(t *testing.T) {
	_, deps := newFakes(t)
	tests := []struct {
		name string
		args []string
		msg  string
	}{
		{"missing url", []string{}, "--prometheus-url is required"},
		{"bad output", baseArgs("-o", "yaml"), "unknown --output"},
		{"bad kind", baseArgs("--kinds", "cronjob"), "unsupported kind"},
		{"bad limit mode", baseArgs("--cpu-limit", "double"), "--cpu-limit"},
		{"bad percentile", baseArgs("--cpu-percentile", "0"), "cpu percentile"},
		{"bad duration", baseArgs("--lookback", "forever"), "invalid value"},
		{"bad quantity", baseArgs("--min-memory", "lots"), "invalid value"},
		{"negative price", baseArgs("--price-vcpu-hour", "-1"), "non-negative"},
		{"too many points", []string{"--prometheus-url", "http://x", "--lookback", "30d", "--step", "1m"}, ""},
		{"stray argument", baseArgs("extra"), "unexpected arguments"},
		{"bad confidence", baseArgs("--fail-min-confidence", "certain"), "--fail-min-confidence"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := run(t, deps, tt.args...)
			if tt.name == "too many points" {
				// Valid flags, but Prometheus would reject the range: runtime error.
				if code != ExitError || !strings.Contains(stderr, "increase the step") {
					t.Fatalf("exit %d stderr %s", code, stderr)
				}
				return
			}
			if code != ExitUsage {
				t.Fatalf("exit %d, want %d; stderr: %s", code, ExitUsage, stderr)
			}
			if !strings.Contains(stderr, tt.msg) {
				t.Errorf("stderr %q does not contain %q", stderr, tt.msg)
			}
		})
	}
}

func TestVersionAndHelp(t *testing.T) {
	_, deps := newFakes(t)
	if code, out, _ := run(t, deps, "--version"); code != ExitOK || out != "kube-rightsizer test\n" {
		t.Errorf("version: %d %q", code, out)
	}
	if code, _, stderr := run(t, deps, "--help"); code != ExitOK || !strings.Contains(stderr, "Exit codes") {
		t.Errorf("help: %d %q", code, stderr)
	}
}

func TestPrometheusErrorIsRuntimeError(t *testing.T) {
	_, deps := newFakes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	deps.NewProm = func(c prom.Config) (analyze.Fetcher, error) {
		c.URL = srv.URL
		return prom.New(c)
	}
	code, _, stderr := run(t, deps, baseArgs()...)
	if code != ExitError || !strings.Contains(stderr, "prometheus query") {
		t.Fatalf("exit %d stderr %s", code, stderr)
	}
}

func TestKubeErrorIsRuntimeError(t *testing.T) {
	_, deps := newFakes(t)
	deps.NewKube = func(kube.ClientOptions) (kubernetes.Interface, error) {
		return nil, fmt.Errorf("no kubeconfig")
	}
	if code, _, stderr := run(t, deps, baseArgs()...); code != ExitError || !strings.Contains(stderr, "no kubeconfig") {
		t.Fatalf("exit %d stderr %s", code, stderr)
	}
}
