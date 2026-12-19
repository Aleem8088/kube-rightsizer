package recommend

import (
	"errors"
	"math"
)

// Pricing converts reserved resources into money. It is deliberately simple:
// a flat price per vCPU-hour and per GiB-hour of *requested* capacity. Real
// bills depend on node shapes, bin-packing, discounts and idle capacity, so
// every number derived from this is an estimate.
type Pricing struct {
	VCPUHour      float64
	GiBHour       float64
	HoursPerMonth float64
	Currency      string
}

// DefaultPricing returns placeholder prices. They are in the rough range of
// on-demand general-purpose cloud VMs and are meant to be overridden.
func DefaultPricing() Pricing {
	return Pricing{VCPUHour: 0.03, GiBHour: 0.004, HoursPerMonth: 730, Currency: "USD"}
}

// Validate rejects negative or non-finite prices.
func (p Pricing) Validate() error {
	for _, v := range []float64{p.VCPUHour, p.GiBHour, p.HoursPerMonth} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("prices and hours per month must be finite and non-negative")
		}
	}
	return nil
}

// MonthlyCost is the estimated monthly cost of reserving r for each of
// replicas pods.
func (p Pricing) MonthlyCost(r Resources, replicas int32) float64 {
	cores := float64(r.CPUMilli) / 1000
	gib := float64(r.MemoryBytes) / (1 << 30)
	return (cores*p.VCPUHour + gib*p.GiBHour) * p.HoursPerMonth * float64(replicas)
}

// MonthlySaving is the estimated monthly difference between reserving the
// current and the recommended requests. Negative means the recommendation
// costs more (the container is under-provisioned today).
func (p Pricing) MonthlySaving(current, recommended Resources, replicas int32) float64 {
	return p.MonthlyCost(current, replicas) - p.MonthlyCost(recommended, replicas)
}
