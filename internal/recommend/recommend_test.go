package recommend

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	oneToHundred := make([]float64, 100)
	for i := range oneToHundred {
		oneToHundred[i] = float64(i + 1)
	}
	tests := []struct {
		name    string
		samples []float64
		p       float64
		want    float64
	}{
		{"median of even count interpolates", []float64{4, 1, 3, 2}, 50, 2.5},
		{"p100 is the maximum", []float64{4, 1, 3, 2}, 100, 4},
		{"p95 of 1..100", oneToHundred, 95, 95.05},
		{"p99 of 1..100", oneToHundred, 99, 99.01},
		{"single sample", []float64{7}, 95, 7},
		{"NaN and Inf are ignored", []float64{math.NaN(), 1, math.Inf(1), 3}, 100, 3},
		{"tiny percentile is close to the minimum", []float64{10, 20}, 0.001, 10.0001},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Percentile(tt.samples, tt.p)
			if math.Abs(got-tt.want) > 1e-9 {
				t.Fatalf("Percentile(%v, %v) = %v, want %v", tt.samples, tt.p, got, tt.want)
			}
		})
	}
}

func TestPercentileInvalid(t *testing.T) {
	for _, tc := range []struct {
		samples []float64
		p       float64
	}{
		{nil, 95},
		{[]float64{math.NaN()}, 95},
		{[]float64{1}, 0},
		{[]float64{1}, 101},
		{[]float64{1}, math.NaN()},
	} {
		if got := Percentile(tc.samples, tc.p); !math.IsNaN(got) {
			t.Errorf("Percentile(%v, %v) = %v, want NaN", tc.samples, tc.p, got)
		}
	}
}

func TestPercentileDoesNotMutateInput(t *testing.T) {
	in := []float64{3, 1, 2}
	_ = Percentile(in, 50)
	if !slices.Equal(in, []float64{3, 1, 2}) {
		t.Fatalf("input was modified: %v", in)
	}
}

func TestRoundUp(t *testing.T) {
	tests := []struct {
		v    float64
		step int64
		want int64
	}{
		{10, 5, 10},
		{10.0000000001, 5, 10},
		{10.1, 5, 15},
		{11, 5, 15},
		{0.2, 1, 1},
		{3, 0, 3},
		{100.5 * Mi, 4 * Mi, 104 * Mi},
	}
	for _, tt := range tests {
		if got := roundUp(tt.v, tt.step); got != tt.want {
			t.Errorf("roundUp(%v, %d) = %d, want %d", tt.v, tt.step, got, tt.want)
		}
	}
}

// testPolicy is a small window so that coverage numbers are easy to reason
// about: 1h lookback at 1m step = 61 expected timestamps.
func testPolicy() Policy {
	p := DefaultPolicy()
	p.Lookback = time.Hour
	p.Step = time.Minute
	p.MinDataSpan = 30 * time.Minute
	return p
}

func constant(n int, v float64) []float64 {
	s := make([]float64, n)
	for i := range s {
		s[i] = v
	}
	return s
}

func fullUsage(cpuCores, memBytes float64) Usage {
	return Usage{CPUCores: constant(61, cpuCores), MemoryBytes: constant(61, memBytes), Timestamps: 61, Span: time.Hour}
}

func TestCompute(t *testing.T) {
	nan := math.NaN()
	tests := []struct {
		name       string
		policy     func(*Policy)
		current    Current
		usage      Usage
		wantStatus Status
		wantConf   Confidence
		wantReq    Resources
		wantLim    Resources
		wantOver   [2]float64 // cpu, memory; NaN means "not comparable"
		wantNote   string
	}{
		{
			name:       "no data keeps current values",
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      Usage{},
			wantStatus: StatusNoData,
			wantConf:   ConfidenceNone,
			wantReq:    Resources{500, 512 * Mi},
			wantOver:   [2]float64{nan, nan},
		},
		{
			name:       "only cpu data is insufficient",
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      Usage{CPUCores: constant(61, 0.1), Timestamps: 61, Span: time.Hour},
			wantStatus: StatusInsufficient,
			wantConf:   ConfidenceNone,
			wantReq:    Resources{500, 512 * Mi},
			wantOver:   [2]float64{nan, nan},
			wantNote:   "only one of CPU or memory",
		},
		{
			name:       "short history is insufficient",
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      Usage{CPUCores: constant(10, 0.1), MemoryBytes: constant(10, 100*Mi), Timestamps: 10, Span: 9 * time.Minute},
			wantStatus: StatusInsufficient,
			wantConf:   ConfidenceNone,
			wantReq:    Resources{500, 512 * Mi},
			wantOver:   [2]float64{nan, nan},
			wantNote:   "only 9m0s of data, need 30m0s",
		},
		{
			name: "over-provisioned deployment",
			current: Current{
				Requests: Resources{500, 512 * Mi},
				Limits:   Resources{1000, 1024 * Mi},
			},
			usage:      fullUsage(0.1, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			// 100m * 1.15 = 115m; 100Mi * 1.2 = 120Mi (already a 4Mi multiple)
			wantReq:  Resources{115, 120 * Mi},
			wantLim:  Resources{1000, 120 * Mi},
			wantOver: [2]float64{77, 76.5625},
		},
		{
			name:       "idle container is clamped to the floors",
			current:    Current{Requests: Resources{250, 256 * Mi}},
			usage:      fullUsage(0.001, 1*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{10, 32 * Mi},
			wantLim:    Resources{0, 32 * Mi},
			wantOver:   [2]float64{96, 87.5},
			wantNote:   "clamped to the minimum floor",
		},
		{
			name: "within tolerance keeps current values",
			current: Current{
				Requests: Resources{120, 120 * Mi},
				Limits:   Resources{0, 120 * Mi},
			},
			usage:      fullUsage(0.1, 100*Mi), // would be 115m / 120Mi
			wantStatus: StatusOK,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{120, 120 * Mi},
			wantLim:    Resources{0, 120 * Mi},
			wantOver:   [2]float64{0, 0},
		},
		{
			name:       "under-provisioned container grows",
			current:    Current{Requests: Resources{50, 64 * Mi}},
			usage:      fullUsage(0.2, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{230, 120 * Mi},
			wantLim:    Resources{0, 120 * Mi},
			wantOver:   [2]float64{-360, -87.5},
		},
		{
			name:       "missing requests are not comparable",
			current:    Current{},
			usage:      fullUsage(0.2, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{230, 120 * Mi},
			wantLim:    Resources{0, 120 * Mi},
			wantOver:   [2]float64{nan, nan},
		},
		{
			name:       "kept cpu limit is raised to the request",
			current:    Current{Requests: Resources{50, 120 * Mi}, Limits: Resources{100, 120 * Mi}},
			usage:      fullUsage(0.2, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{230, 120 * Mi},
			wantLim:    Resources{230, 120 * Mi},
			wantOver:   [2]float64{-360, 0},
			wantNote:   "cpu limit raised",
		},
		{
			name:       "unset cpu limit removes an existing one",
			policy:     func(p *Policy) { p.CPULimit = LimitUnset },
			current:    Current{Requests: Resources{115, 120 * Mi}, Limits: Resources{2000, 120 * Mi}},
			usage:      fullUsage(0.1, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{115, 120 * Mi},
			wantLim:    Resources{0, 120 * Mi},
			wantOver:   [2]float64{0, 0},
			wantNote:   "remove cpu limit",
		},
		{
			name:       "keep memory limit without a limit stays unlimited",
			policy:     func(p *Policy) { p.MemoryLimit = LimitKeep },
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      fullUsage(0.1, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{115, 120 * Mi},
			wantLim:    Resources{0, 0},
			wantOver:   [2]float64{77, 76.5625},
		},
		{
			name:       "cpu limit equal to request",
			policy:     func(p *Policy) { p.CPULimit = LimitRequest },
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      fullUsage(0.1, 100*Mi),
			wantStatus: StatusResize,
			wantConf:   ConfidenceHigh,
			wantReq:    Resources{115, 120 * Mi},
			wantLim:    Resources{115, 120 * Mi},
			wantOver:   [2]float64{77, 76.5625},
		},
		{
			name:       "partial coverage lowers confidence to medium",
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      Usage{CPUCores: constant(30, 0.1), MemoryBytes: constant(30, 100*Mi), Timestamps: 30, Span: 59 * time.Minute},
			wantStatus: StatusResize,
			wantConf:   ConfidenceMedium,
			wantReq:    Resources{115, 120 * Mi},
			wantLim:    Resources{0, 120 * Mi},
			wantOver:   [2]float64{77, 76.5625},
		},
		{
			name:       "sparse coverage is low confidence",
			current:    Current{Requests: Resources{500, 512 * Mi}},
			usage:      Usage{CPUCores: constant(10, 0.1), MemoryBytes: constant(10, 100*Mi), Timestamps: 10, Span: 45 * time.Minute},
			wantStatus: StatusResize,
			wantConf:   ConfidenceLow,
			wantReq:    Resources{115, 120 * Mi},
			wantLim:    Resources{0, 120 * Mi},
			wantOver:   [2]float64{77, 76.5625},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testPolicy()
			if tt.policy != nil {
				tt.policy(&p)
			}
			if err := p.Validate(); err != nil {
				t.Fatalf("invalid test policy: %v", err)
			}
			got := Compute(p, tt.current, tt.usage)
			if got.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q (notes %v)", got.Status, tt.wantStatus, got.Notes)
			}
			if got.Confidence != tt.wantConf {
				t.Errorf("confidence = %q, want %q", got.Confidence, tt.wantConf)
			}
			if got.Requests != tt.wantReq {
				t.Errorf("requests = %+v, want %+v", got.Requests, tt.wantReq)
			}
			if tt.wantStatus == StatusResize || tt.wantStatus == StatusOK {
				if got.Limits != tt.wantLim {
					t.Errorf("limits = %+v, want %+v", got.Limits, tt.wantLim)
				}
			}
			checkPct(t, "over cpu", got.OverCPU, tt.wantOver[0])
			checkPct(t, "over memory", got.OverMemory, tt.wantOver[1])
			if tt.wantNote != "" && !slices.ContainsFunc(got.Notes, func(n string) bool { return strings.Contains(n, tt.wantNote) }) {
				t.Errorf("notes %q do not mention %q", got.Notes, tt.wantNote)
			}
		})
	}
}

func checkPct(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.IsNaN(want) {
		if !math.IsNaN(got) {
			t.Errorf("%s = %v, want NaN", name, got)
		}
		return
	}
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestComputeMemoryPercentile(t *testing.T) {
	mem := append(constant(99, 100*Mi), 400*Mi) // one spike
	u := Usage{CPUCores: constant(100, 0.1), MemoryBytes: mem, Timestamps: 61, Span: time.Hour}
	cur := Current{Requests: Resources{500, 1024 * Mi}}

	peak := testPolicy()
	if got := Compute(peak, cur, u).Requests.MemoryBytes; got != 480*Mi {
		t.Errorf("peak: memory request = %dMi, want 480Mi", got/Mi)
	}

	p99 := testPolicy()
	p99.MemoryPercentile = 99
	// p99 = 100Mi + 0.01*300Mi = 103Mi; *1.2 = 123.6Mi; rounded up to 124Mi
	if got := Compute(p99, cur, u).Requests.MemoryBytes; got != 124*Mi {
		t.Errorf("p99: memory request = %dMi, want 124Mi", got/Mi)
	}
}

func TestConfidenceFor(t *testing.T) {
	tests := []struct {
		cov  float64
		want Confidence
	}{
		{1, ConfidenceHigh},
		{0.75, ConfidenceHigh},
		{0.74, ConfidenceMedium},
		{0.40, ConfidenceMedium},
		{0.39, ConfidenceLow},
		{0, ConfidenceLow},
	}
	for _, tt := range tests {
		if got := ConfidenceFor(tt.cov); got != tt.want {
			t.Errorf("ConfidenceFor(%v) = %s, want %s", tt.cov, got, tt.want)
		}
	}
	ordered := ConfidenceHigh.Rank() > ConfidenceMedium.Rank() && ConfidenceMedium.Rank() > ConfidenceLow.Rank() && ConfidenceLow.Rank() > ConfidenceNone.Rank()
	if !ordered {
		t.Error("confidence ranks are not ordered")
	}
}

func TestPolicyValidate(t *testing.T) {
	if err := DefaultPolicy().Validate(); err != nil {
		t.Fatalf("default policy invalid: %v", err)
	}
	tests := []struct {
		name string
		mod  func(*Policy)
	}{
		{"cpu percentile zero", func(p *Policy) { p.CPUPercentile = 0 }},
		{"memory percentile above 100", func(p *Policy) { p.MemoryPercentile = 101 }},
		{"negative headroom", func(p *Policy) { p.CPUHeadroom = -0.1 }},
		{"zero cpu floor", func(p *Policy) { p.MinCPUMilli = 0 }},
		{"tiny memory floor", func(p *Policy) { p.MinMemoryBytes = 1024 }},
		{"tolerance of 100%", func(p *Policy) { p.Tolerance = 1 }},
		{"bad cpu limit mode", func(p *Policy) { p.CPULimit = "double" }},
		{"lookback shorter than step", func(p *Policy) { p.Lookback = time.Minute; p.Step = 5 * time.Minute; p.MinDataSpan = 0 }},
		{"min data longer than lookback", func(p *Policy) { p.MinDataSpan = 8 * 24 * time.Hour }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := DefaultPolicy()
			tt.mod(&p)
			if err := p.Validate(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestParsers(t *testing.T) {
	if _, err := ParseLimitMode("keep"); err != nil {
		t.Error(err)
	}
	if _, err := ParseLimitMode("nope"); err == nil {
		t.Error("expected error for bad limit mode")
	}
	if c, err := ParseConfidence("medium"); err != nil || c != ConfidenceMedium {
		t.Errorf("ParseConfidence(medium) = %v, %v", c, err)
	}
	if _, err := ParseConfidence("none"); err == nil {
		t.Error("none is not a valid threshold")
	}
}

func TestPricing(t *testing.T) {
	p := DefaultPricing()
	tests := []struct {
		name     string
		r        Resources
		replicas int32
		want     float64
	}{
		{"one core one GiB two replicas", Resources{1000, 1024 * Mi}, 2, (0.03 + 0.004) * 730 * 2},
		{"half a core only", Resources{500, 0}, 1, 0.5 * 0.03 * 730},
		{"zero replicas cost nothing", Resources{1000, 1024 * Mi}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.MonthlyCost(tt.r, tt.replicas); math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("MonthlyCost = %v, want %v", got, tt.want)
			}
		})
	}
	saving := p.MonthlySaving(Resources{500, 512 * Mi}, Resources{115, 120 * Mi}, 3)
	want := (0.385*0.03 + (392.0/1024)*0.004) * 730 * 3
	if math.Abs(saving-want) > 1e-9 {
		t.Errorf("MonthlySaving = %v, want %v", saving, want)
	}
	if s := p.MonthlySaving(Resources{50, 64 * Mi}, Resources{230, 120 * Mi}, 1); s >= 0 {
		t.Errorf("growing a container should cost money, got saving %v", s)
	}
	if err := (Pricing{VCPUHour: -1}).Validate(); err == nil {
		t.Error("negative price should be rejected")
	}
	if err := p.Validate(); err != nil {
		t.Error(err)
	}
}
