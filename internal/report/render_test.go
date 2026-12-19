package report

import (
	"bytes"
	"encoding/json"
	"flag"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
)

var update = flag.Bool("update", false, "rewrite golden files")

func sample() *Report {
	end := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pct := NewPct
	return &Report{
		GeneratedAt: end,
		Window:      Window{Start: end.Add(-7 * 24 * time.Hour), End: end, Lookback: "1w", Step: "5m", RateWindow: "5m"},
		Policy: Policy{CPUPercentile: 95, MemoryPercentile: 100, CPUHeadroomPct: 15, MemoryHeadroomPct: 20,
			MinCPU: "10m", MinMemory: "32Mi", TolerancePct: 10, CPULimit: "unset", MemoryLimit: "request", MinData: "1d"},
		Pricing: Pricing{VCPUHour: 0.03, GiBHour: 0.004, HoursPerMonth: 730, Currency: "USD", Note: EstimateNote},
		Summary: Summary{Workloads: 2, Containers: 3, Resize: 1, OK: 1, InsufficientData: 1,
			CurrentMonthlyCostEstimate: 40.88, RecommendedMonthlyCostEstimate: 12.23, MonthlySavingEstimate: 28.65},
		Workloads: []*Workload{
			{Kind: "Deployment", Namespace: "shop", Name: "web", Replicas: 3, HPA: "web", Containers: []*Container{
				{
					Name: "app", Status: "resize", Confidence: "high", CoveragePct: 100, DataSpan: "1w", Samples: 12000,
					Observed:              &Observed{CPUMillicores: 98.2, MemoryBytes: 99 * (1 << 20)},
					Current:               ResourceSet{Requests: NewQuantities(recommend.Resources{CPUMilli: 500, MemoryBytes: 512 << 20}), Limits: NewQuantities(recommend.Resources{CPUMilli: 2000, MemoryBytes: 1 << 30})},
					Recommended:           ResourceSet{Requests: NewQuantities(recommend.Resources{CPUMilli: 115, MemoryBytes: 120 << 20}), Limits: NewQuantities(recommend.Resources{MemoryBytes: 120 << 20})},
					OverProvisionPct:      pct(77, 76.5625),
					MonthlySavingEstimate: 28.65,
					Notes:                 []string{"remove cpu limit", "HPA web targets this workload: changing the CPU request changes utilisation-based scaling"},
				},
				{
					Name: "proxy", Status: "ok", Confidence: "medium", CoveragePct: 60, DataSpan: "4d4h", Samples: 4000,
					Observed:         &Observed{CPUMillicores: 80, MemoryBytes: 50 << 20},
					Current:          ResourceSet{Requests: NewQuantities(recommend.Resources{CPUMilli: 100, MemoryBytes: 64 << 20}), Limits: NewQuantities(recommend.Resources{MemoryBytes: 64 << 20})},
					Recommended:      ResourceSet{Requests: NewQuantities(recommend.Resources{CPUMilli: 100, MemoryBytes: 64 << 20}), Limits: NewQuantities(recommend.Resources{MemoryBytes: 64 << 20})},
					OverProvisionPct: pct(0, 0),
				},
			}},
			{Kind: "StatefulSet", Namespace: "shop", Name: "db", Replicas: 1, Containers: []*Container{
				{
					Name: "postgres", Status: "insufficient-data", Confidence: "none", CoveragePct: 5, DataSpan: "2h", Samples: 48,
					Current:          ResourceSet{Requests: NewQuantities(recommend.Resources{CPUMilli: 2000, MemoryBytes: 4 << 30})},
					Recommended:      ResourceSet{Requests: NewQuantities(recommend.Resources{CPUMilli: 2000, MemoryBytes: 4 << 30})},
					OverProvisionPct: pct(math.NaN(), math.NaN()),
					Notes:            []string{"only 2h0m0s of data, need 24h0m0s"},
				},
			}},
		},
	}
}

func TestGolden(t *testing.T) {
	for _, f := range Formats {
		t.Run(string(f), func(t *testing.T) {
			var buf bytes.Buffer
			if err := Render(&buf, sample(), f); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", string(f)+".golden")
			if *update {
				if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run go test ./internal/report -update)", err)
			}
			if got := strings.ReplaceAll(buf.String(), "\r\n", "\n"); got != strings.ReplaceAll(string(want), "\r\n", "\n") {
				t.Errorf("%s output differs from %s:\n--- got ---\n%s", f, path, got)
			}
		})
	}
}

func TestRenderUnknownFormat(t *testing.T) {
	if err := Render(&bytes.Buffer{}, sample(), "xml"); err == nil {
		t.Fatal("expected an error")
	}
}

func TestKustomizePatchIsValidStrategicMerge(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, sample(), FormatKustomize); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	containers := doc["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("only the changed container should be patched, got %d", len(containers))
	}
	limits := containers[0].(map[string]any)["resources"].(map[string]any)["limits"].(map[string]any)
	if v, ok := limits["cpu"]; !ok || v != nil {
		t.Errorf("cpu limit should be null (delete), got %v present=%v", v, ok)
	}
	if limits["memory"] != "120Mi" {
		t.Errorf("memory limit = %v", limits["memory"])
	}
}

func TestNoChanges(t *testing.T) {
	r := sample()
	r.Workloads = r.Workloads[1:]
	for f, want := range map[Format]string{
		FormatKustomize: "no changes recommended",
		FormatKubectl:   "no changes recommended",
		FormatMarkdown:  "No changes recommended.",
	} {
		var buf bytes.Buffer
		if err := Render(&buf, r, f); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), want) {
			t.Errorf("%s: missing %q in\n%s", f, want, buf.String())
		}
	}
}

func TestJSONNullPercentages(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, sample(), FormatJSON); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Workloads []struct {
			Containers []struct {
				OverProvisionPct map[string]*float64 `json:"overProvisionPct"`
			} `json:"containers"`
		} `json:"workloads"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if p := out.Workloads[1].Containers[0].OverProvisionPct; p["cpu"] != nil || p["memory"] != nil {
		t.Errorf("insufficient-data container should have null percentages, got %v", p)
	}
	if p := out.Workloads[0].Containers[0].OverProvisionPct["memory"]; p == nil || *p != 76.6 {
		t.Errorf("memory pct should be rounded to 76.6, got %v", p)
	}
}

func TestFormatQuantities(t *testing.T) {
	cpu := map[int64]string{0: "", 5: "5m", 250: "250m", 1000: "1", 1500: "1500m", 4000: "4"}
	for in, want := range cpu {
		if got := FormatCPU(in); got != want {
			t.Errorf("FormatCPU(%d) = %q, want %q", in, got, want)
		}
	}
	mem := map[int64]string{0: "", 120 << 20: "120Mi", 1 << 30: "1Gi", 1536 << 20: "1536Mi", 500e6: "500M", 1e9: "1G", 1023: "1023", 2048: "2Ki"}
	for in, want := range mem {
		if got := FormatMemory(in); got != want {
			t.Errorf("FormatMemory(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"deployment/web": "deployment/web",
		"it's":           `'it'\''s'`,
		"a b":            "'a b'",
		"":               "''",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
