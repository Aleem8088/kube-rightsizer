// Package report holds the report data model and renders it as a table,
// JSON, Markdown, kustomize strategic-merge patches or kubectl commands.
package report

import (
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
)

// Report is the full result of one analysis run.
type Report struct {
	GeneratedAt time.Time   `json:"generatedAt"`
	Window      Window      `json:"window"`
	Policy      Policy      `json:"policy"`
	Pricing     Pricing     `json:"pricing"`
	Summary     Summary     `json:"summary"`
	Workloads   []*Workload `json:"workloads"`
	Warnings    []string    `json:"warnings,omitempty"`
}

// Window is the analysed time range.
type Window struct {
	Start      time.Time `json:"start"`
	End        time.Time `json:"end"`
	Lookback   string    `json:"lookback"`
	Step       string    `json:"step"`
	RateWindow string    `json:"rateWindow"`
}

// Policy echoes the knobs used, so a report is self-describing.
type Policy struct {
	CPUPercentile     float64 `json:"cpuPercentile"`
	MemoryPercentile  float64 `json:"memoryPercentile"`
	CPUHeadroomPct    float64 `json:"cpuHeadroomPct"`
	MemoryHeadroomPct float64 `json:"memoryHeadroomPct"`
	MinCPU            string  `json:"minCpu"`
	MinMemory         string  `json:"minMemory"`
	TolerancePct      float64 `json:"tolerancePct"`
	CPULimit          string  `json:"cpuLimit"`
	MemoryLimit       string  `json:"memoryLimit"`
	MinData           string  `json:"minData"`
}

// Pricing echoes the price inputs and labels the numbers as estimates.
type Pricing struct {
	VCPUHour      float64 `json:"vcpuHour"`
	GiBHour       float64 `json:"gibHour"`
	HoursPerMonth float64 `json:"hoursPerMonth"`
	Currency      string  `json:"currency"`
	Note          string  `json:"note"`
}

// EstimateNote is attached to every rendering that shows money.
const EstimateNote = "Estimate only: (requests x replicas) priced per vCPU-hour and GiB-hour. Real bills depend on node shapes, bin-packing, discounts and idle capacity."

// Summary aggregates the containers.
type Summary struct {
	Workloads                      int     `json:"workloads"`
	Containers                     int     `json:"containers"`
	Resize                         int     `json:"resize"`
	OK                             int     `json:"ok"`
	InsufficientData               int     `json:"insufficientData"`
	NoData                         int     `json:"noData"`
	CurrentMonthlyCostEstimate     float64 `json:"currentMonthlyCostEstimate"`
	RecommendedMonthlyCostEstimate float64 `json:"recommendedMonthlyCostEstimate"`
	MonthlySavingEstimate          float64 `json:"monthlySavingEstimate"`
}

// Workload is one controller in the report.
type Workload struct {
	Kind       string       `json:"kind"`
	Namespace  string       `json:"namespace"`
	Name       string       `json:"name"`
	Replicas   int32        `json:"replicas"`
	HPA        string       `json:"hpa,omitempty"`
	Containers []*Container `json:"containers"`
}

// Ref is "kind/name" as kubectl writes it.
func (w *Workload) Ref() string { return strings.ToLower(w.Kind) + "/" + w.Name }

// Container is the recommendation for one container.
type Container struct {
	Name                  string      `json:"name"`
	Status                string      `json:"status"`
	Confidence            string      `json:"confidence"`
	CoveragePct           float64     `json:"coveragePct"`
	DataSpan              string      `json:"dataSpan"`
	Samples               int         `json:"samples"`
	Observed              *Observed   `json:"observed,omitempty"`
	Current               ResourceSet `json:"current"`
	Recommended           ResourceSet `json:"recommended"`
	OverProvisionPct      Pct         `json:"overProvisionPct"`
	MonthlySavingEstimate float64     `json:"monthlySavingEstimate"`
	Notes                 []string    `json:"notes,omitempty"`
}

// Changed reports whether any request or limit differs.
func (c *Container) Changed() bool {
	return c.Status == string(recommend.StatusResize)
}

// Observed is the usage percentile before headroom.
type Observed struct {
	CPUMillicores float64 `json:"cpuMillicores"`
	MemoryBytes   float64 `json:"memoryBytes"`
}

// ResourceSet is requests and limits.
type ResourceSet struct {
	Requests Quantities `json:"requests"`
	Limits   Quantities `json:"limits"`
}

// Quantities carries both machine and Kubernetes-formatted values. Empty
// strings / zero mean "not set".
type Quantities struct {
	CPU           string `json:"cpu,omitempty"`
	Memory        string `json:"memory,omitempty"`
	CPUMillicores int64  `json:"cpuMillicores"`
	MemoryBytes   int64  `json:"memoryBytes"`
}

// NewQuantities formats a recommend.Resources.
func NewQuantities(r recommend.Resources) Quantities {
	return Quantities{CPU: FormatCPU(r.CPUMilli), Memory: FormatMemory(r.MemoryBytes), CPUMillicores: r.CPUMilli, MemoryBytes: r.MemoryBytes}
}

// Pct holds optional percentages (nil when not comparable).
type Pct struct {
	CPU    *float64 `json:"cpu"`
	Memory *float64 `json:"memory"`
}

// NewPct converts NaN to nil and rounds to one decimal.
func NewPct(cpu, mem float64) Pct {
	conv := func(v float64) *float64 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		r := math.Round(v*10) / 10
		return &r
	}
	return Pct{CPU: conv(cpu), Memory: conv(mem)}
}

// FormatCPU renders millicores as Kubernetes would ("250m", "2").
func FormatCPU(m int64) string {
	if m <= 0 {
		return ""
	}
	if m%1000 == 0 {
		return fmt.Sprintf("%d", m/1000)
	}
	return fmt.Sprintf("%dm", m)
}

// FormatMemory renders bytes with the largest exact binary or decimal suffix.
func FormatMemory(b int64) string {
	if b <= 0 {
		return ""
	}
	for _, u := range []struct {
		n int64
		s string
	}{{1 << 40, "Ti"}, {1 << 30, "Gi"}, {1 << 20, "Mi"}, {1 << 10, "Ki"}, {1e12, "T"}, {1e9, "G"}, {1e6, "M"}, {1e3, "k"}} {
		if b%u.n == 0 {
			return fmt.Sprintf("%d%s", b/u.n, u.s)
		}
	}
	return fmt.Sprintf("%d", b)
}

// Format is an output format name.
type Format string

const (
	FormatTable     Format = "table"
	FormatJSON      Format = "json"
	FormatMarkdown  Format = "markdown"
	FormatKustomize Format = "kustomize"
	FormatKubectl   Format = "kubectl"
)

// Formats lists every supported format.
var Formats = []Format{FormatTable, FormatJSON, FormatMarkdown, FormatKustomize, FormatKubectl}

// Render writes r in the given format.
func Render(w io.Writer, r *Report, f Format) error {
	switch f {
	case FormatTable:
		return renderTable(w, r)
	case FormatJSON:
		return renderJSON(w, r)
	case FormatMarkdown:
		return renderMarkdown(w, r)
	case FormatKustomize:
		return renderKustomize(w, r)
	case FormatKubectl:
		return renderKubectl(w, r)
	}
	return fmt.Errorf("unknown output format %q", f)
}
