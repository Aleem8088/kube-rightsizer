package recommend

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Mi is one mebibyte in bytes.
const Mi = 1 << 20

// Resources is a CPU/memory pair. Zero means "not set".
type Resources struct {
	CPUMilli    int64 // millicores
	MemoryBytes int64 // bytes
}

// LimitMode controls how a recommended limit is derived.
type LimitMode string

const (
	// LimitKeep keeps the current limit, raising it to the recommended
	// request if it would otherwise end up below it. No limit stays no limit.
	LimitKeep LimitMode = "keep"
	// LimitUnset recommends having no limit at all.
	LimitUnset LimitMode = "unset"
	// LimitRequest sets the limit equal to the recommended request.
	LimitRequest LimitMode = "request"
)

// ParseLimitMode validates a limit mode string.
func ParseLimitMode(s string) (LimitMode, error) {
	switch m := LimitMode(s); m {
	case LimitKeep, LimitUnset, LimitRequest:
		return m, nil
	}
	return "", fmt.Errorf("invalid limit mode %q (want keep, unset or request)", s)
}

// Policy is the full set of knobs that turn observed usage into a
// recommendation. All percentages are expressed as fractions
// (0.15 == 15%) except the percentiles, which are 0-100.
type Policy struct {
	CPUPercentile    float64 // percentile of CPU usage samples, e.g. 95
	MemoryPercentile float64 // percentile of memory samples, 100 == peak
	CPUHeadroom      float64 // added on top of the observed CPU percentile
	MemoryHeadroom   float64 // added on top of the observed memory percentile
	MinCPUMilli      int64   // floor for the CPU request
	MinMemoryBytes   int64   // floor for the memory request
	CPUStepMilli     int64   // CPU requests are rounded up to this granularity
	MemoryStepBytes  int64   // memory requests are rounded up to this granularity
	Tolerance        float64 // relative changes at or below this keep the current request
	CPULimit         LimitMode
	MemoryLimit      LimitMode
	Lookback         time.Duration // analysis window
	Step             time.Duration // query resolution
	MinDataSpan      time.Duration // below this observed span no recommendation is made
}

// DefaultPolicy returns the defaults documented in the README.
func DefaultPolicy() Policy {
	return Policy{
		CPUPercentile:    95,
		MemoryPercentile: 100,
		CPUHeadroom:      0.15,
		MemoryHeadroom:   0.20,
		MinCPUMilli:      10,
		MinMemoryBytes:   32 * Mi,
		CPUStepMilli:     5,
		MemoryStepBytes:  4 * Mi,
		Tolerance:        0.10,
		CPULimit:         LimitKeep,
		MemoryLimit:      LimitRequest,
		Lookback:         7 * 24 * time.Hour,
		Step:             5 * time.Minute,
		MinDataSpan:      24 * time.Hour,
	}
}

// Validate reports the first problem with the policy.
func (p Policy) Validate() error {
	var errs []error
	if p.CPUPercentile <= 0 || p.CPUPercentile > 100 {
		errs = append(errs, fmt.Errorf("cpu percentile must be in (0, 100], got %v", p.CPUPercentile))
	}
	if p.MemoryPercentile <= 0 || p.MemoryPercentile > 100 {
		errs = append(errs, fmt.Errorf("memory percentile must be in (0, 100], got %v", p.MemoryPercentile))
	}
	if p.CPUHeadroom < 0 || p.MemoryHeadroom < 0 {
		errs = append(errs, errors.New("headroom must not be negative"))
	}
	if p.MinCPUMilli < 1 {
		errs = append(errs, errors.New("minimum CPU must be at least 1m"))
	}
	if p.MinMemoryBytes < Mi {
		errs = append(errs, errors.New("minimum memory must be at least 1Mi"))
	}
	if p.CPUStepMilli < 1 || p.MemoryStepBytes < 1 {
		errs = append(errs, errors.New("rounding steps must be positive"))
	}
	if p.Tolerance < 0 || p.Tolerance >= 1 {
		errs = append(errs, fmt.Errorf("tolerance must be in [0, 1), got %v", p.Tolerance))
	}
	if _, err := ParseLimitMode(string(p.CPULimit)); err != nil {
		errs = append(errs, fmt.Errorf("cpu limit: %w", err))
	}
	if _, err := ParseLimitMode(string(p.MemoryLimit)); err != nil {
		errs = append(errs, fmt.Errorf("memory limit: %w", err))
	}
	if p.Step <= 0 || p.Lookback < p.Step {
		errs = append(errs, errors.New("lookback must be at least one step and step must be positive"))
	}
	if p.MinDataSpan < 0 || p.MinDataSpan > p.Lookback {
		errs = append(errs, errors.New("minimum data span must be between 0 and the lookback"))
	}
	return errors.Join(errs...)
}

// ExpectedSteps is the number of evaluation timestamps a range query over
// the lookback window returns for a series that existed the whole time.
func (p Policy) ExpectedSteps() int {
	return int(p.Lookback/p.Step) + 1
}

// Usage is the pooled observation for one container of one workload, across
// every pod of that workload seen in the window.
type Usage struct {
	CPUCores    []float64 // per pod, per step
	MemoryBytes []float64 // per pod, per step
	// Timestamps is the number of distinct evaluation timestamps that had at
	// least one sample (from any pod).
	Timestamps int
	// Span is the time between the first and last sample.
	Span time.Duration
}

// Status summarises what the tool thinks should happen to a container.
type Status string

const (
	StatusNoData       Status = "no-data"           // nothing in Prometheus
	StatusInsufficient Status = "insufficient-data" // too little history to trust
	StatusOK           Status = "ok"                // current values are within tolerance
	StatusResize       Status = "resize"            // a change is recommended
)

// Confidence grades how much of the lookback window had data.
type Confidence string

const (
	ConfidenceNone   Confidence = "none"
	ConfidenceLow    Confidence = "low"
	ConfidenceMedium Confidence = "medium"
	ConfidenceHigh   Confidence = "high"
)

// Rank orders confidence levels; higher is better.
func (c Confidence) Rank() int {
	switch c {
	case ConfidenceLow:
		return 1
	case ConfidenceMedium:
		return 2
	case ConfidenceHigh:
		return 3
	}
	return 0
}

// ParseConfidence validates a confidence string.
func ParseConfidence(s string) (Confidence, error) {
	switch c := Confidence(s); c {
	case ConfidenceLow, ConfidenceMedium, ConfidenceHigh:
		return c, nil
	}
	return "", fmt.Errorf("invalid confidence %q (want low, medium or high)", s)
}

// Coverage thresholds for confidence grading.
const (
	HighCoverage   = 0.75
	MediumCoverage = 0.40
)

// ConfidenceFor grades a coverage ratio.
func ConfidenceFor(coverage float64) Confidence {
	switch {
	case coverage >= HighCoverage:
		return ConfidenceHigh
	case coverage >= MediumCoverage:
		return ConfidenceMedium
	default:
		return ConfidenceLow
	}
}

// Current is what the container asks for today.
type Current struct {
	Requests Resources
	Limits   Resources
}

// Result is the recommendation for one container.
type Result struct {
	Status     Status
	Confidence Confidence
	Coverage   float64 // 0..1, share of expected timestamps that had data
	Span       time.Duration
	Samples    int // total CPU + memory samples used

	ObservedCPUMilli    float64 // CPU percentile, before headroom
	ObservedMemoryBytes float64 // memory percentile, before headroom

	Requests Resources // recommended requests
	Limits   Resources // recommended limits (0 == no limit)

	// OverCPU/OverMemory are (current - recommended) / current * 100 for the
	// request. Positive means over-provisioned, negative under-provisioned.
	// NaN when there is no current request to compare with.
	OverCPU    float64
	OverMemory float64

	Notes []string
}

// Compute turns usage into a recommendation for a single container.
//
// The order of operations is: percentile -> headroom -> floor -> round up to
// the step -> tolerance check against the current request. Limits are then
// derived from the final request according to the limit modes.
func Compute(p Policy, cur Current, u Usage) Result {
	r := Result{
		Status:     StatusNoData,
		Confidence: ConfidenceNone,
		Requests:   cur.Requests,
		Limits:     cur.Limits,
		Span:       u.Span,
		Samples:    len(u.CPUCores) + len(u.MemoryBytes),
		OverCPU:    math.NaN(),
		OverMemory: math.NaN(),
	}
	if len(u.CPUCores) == 0 && len(u.MemoryBytes) == 0 {
		return r
	}
	r.Coverage = math.Min(1, float64(u.Timestamps)/float64(p.ExpectedSteps()))

	if len(u.CPUCores) == 0 || len(u.MemoryBytes) == 0 {
		r.Status = StatusInsufficient
		r.Notes = append(r.Notes, "only one of CPU or memory has data")
		return r
	}
	if u.Span < p.MinDataSpan {
		r.Status = StatusInsufficient
		r.Notes = append(r.Notes, fmt.Sprintf("only %s of data, need %s", u.Span.Round(time.Second), p.MinDataSpan))
		return r
	}
	r.Confidence = ConfidenceFor(r.Coverage)

	cpuObs := Percentile(u.CPUCores, p.CPUPercentile) * 1000
	memObs := Percentile(u.MemoryBytes, p.MemoryPercentile)
	if math.IsNaN(cpuObs) || math.IsNaN(memObs) {
		r.Status = StatusInsufficient
		r.Confidence = ConfidenceNone
		r.Notes = append(r.Notes, "no finite samples")
		return r
	}
	r.ObservedCPUMilli = cpuObs
	r.ObservedMemoryBytes = memObs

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
	r.Requests = Resources{CPUMilli: cpu, MemoryBytes: mem}

	var note string
	r.Limits.CPUMilli, note = deriveLimit(p.CPULimit, cur.Limits.CPUMilli, cpu, "cpu")
	if note != "" {
		r.Notes = append(r.Notes, note)
	}
	r.Limits.MemoryBytes, note = deriveLimit(p.MemoryLimit, cur.Limits.MemoryBytes, mem, "memory")
	if note != "" {
		r.Notes = append(r.Notes, note)
	}

	r.OverCPU = overPct(cur.Requests.CPUMilli, cpu)
	r.OverMemory = overPct(cur.Requests.MemoryBytes, mem)

	if r.Requests == cur.Requests && r.Limits == cur.Limits {
		r.Status = StatusOK
	} else {
		r.Status = StatusResize
	}
	return r
}

// withinTolerance keeps the current value when the recommendation is close
// enough to it, so that small fluctuations do not cause churn.
func withinTolerance(current, rec int64, tol float64) int64 {
	if current <= 0 {
		return rec
	}
	if math.Abs(float64(rec-current))/float64(current) <= tol {
		return current
	}
	return rec
}

func deriveLimit(mode LimitMode, current, request int64, name string) (int64, string) {
	switch mode {
	case LimitUnset:
		if current > 0 {
			return 0, "remove " + name + " limit"
		}
		return 0, ""
	case LimitRequest:
		return request, ""
	default: // LimitKeep
		if current > 0 && current < request {
			return request, name + " limit raised to match the new request"
		}
		return current, ""
	}
}

func overPct(current, rec int64) float64 {
	if current <= 0 {
		return math.NaN()
	}
	return float64(current-rec) / float64(current) * 100
}
