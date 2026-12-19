// Package cli parses flags, wires the Kubernetes and Prometheus clients
// together and maps the outcome to an exit code.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"

	"github.com/Aleem8088/kube-rightsizer/internal/analyze"
	"github.com/Aleem8088/kube-rightsizer/internal/kube"
	"github.com/Aleem8088/kube-rightsizer/internal/prom"
	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
	"github.com/Aleem8088/kube-rightsizer/internal/report"
)

// Exit codes.
const (
	ExitOK        = 0
	ExitError     = 1 // runtime failure (API unreachable, query error, ...)
	ExitUsage     = 2 // bad flags
	ExitThreshold = 3 // --fail-over-pct / --fail-under-pct breached
)

// TokenEnv is read for the Prometheus bearer token when no token file is
// given. Tokens are never accepted as a flag value so they do not end up in
// shell history or the process list.
const TokenEnv = "PROMETHEUS_BEARER_TOKEN"

// Deps are the side-effecting constructors, replaceable in tests.
type Deps struct {
	NewKube func(kube.ClientOptions) (kubernetes.Interface, error)
	NewProm func(prom.Config) (analyze.Fetcher, error)
	Getenv  func(string) string
	Now     func() time.Time
}

// DefaultDeps uses the real clients.
func DefaultDeps() Deps {
	return Deps{
		NewKube: kube.NewClient,
		NewProm: func(c prom.Config) (analyze.Fetcher, error) { return prom.New(c) },
		Getenv:  os.Getenv,
		Now:     time.Now,
	}
}

type options struct {
	promURL, promTokenFile, promCAFile  string
	promInsecure                        bool
	kubeconfig, kubeContext             string
	inCluster                           bool
	namespaces, excludeNamespaces       listFlag
	selector, kinds, extraSelector      string
	lookback, step, rateWindow, minData durationFlag
	cpuPct, memPct                      float64
	cpuHeadroomPct, memHeadroomPct      float64
	minCPU, minMemory                   quantityFlag
	tolerancePct                        float64
	cpuLimit, memLimit                  string
	priceCPU, priceMem, hours           float64
	currency                            string
	output                              string
	failOverPct, failUnderPct           float64
	failMinConfidence                   string
	timeout                             time.Duration
	showVersion                         bool
}

// Run executes the command and returns the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, deps Deps, version string) int {
	o, fs := newFlagSet(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if o.showVersion {
		fprintf(stdout, "kube-rightsizer %s\n", version)
		return ExitOK
	}
	if fs.NArg() > 0 {
		fprintf(stderr, "error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return ExitUsage
	}

	settings, format, failMin, err := o.settings(deps.Now())
	if err != nil {
		fprintf(stderr, "error: %v\n", err)
		return ExitUsage
	}

	token := strings.TrimSpace(deps.Getenv(TokenEnv))
	if o.promTokenFile != "" {
		b, err := os.ReadFile(o.promTokenFile)
		if err != nil {
			fprintf(stderr, "error: reading Prometheus token file: %v\n", err)
			return ExitUsage
		}
		token = strings.TrimSpace(string(b))
	}
	ua := "kube-rightsizer/" + version
	promClient, err := deps.NewProm(prom.Config{URL: o.promURL, BearerToken: token, CAFile: o.promCAFile, InsecureSkipVerify: o.promInsecure, UserAgent: ua})
	if err != nil {
		fprintf(stderr, "error: %v\n", err)
		return ExitUsage
	}
	kc, err := deps.NewKube(kube.ClientOptions{Kubeconfig: o.kubeconfig, Context: o.kubeContext, InCluster: o.inCluster, UserAgent: ua})
	if err != nil {
		fprintf(stderr, "error: %v\n", err)
		return ExitError
	}

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	rep, err := analyze.Run(ctx, kc, promClient, settings)
	if err != nil {
		fprintf(stderr, "error: %v\n", err)
		return ExitError
	}
	for _, w := range rep.Warnings {
		fprintf(stderr, "warning: %s\n", w)
	}
	if err := report.Render(stdout, rep, format); err != nil {
		fprintf(stderr, "error: rendering output: %v\n", err)
		return ExitError
	}

	if breaches := Gate(rep, o.failOverPct, o.failUnderPct, failMin); len(breaches) > 0 {
		fprintf(stderr, "threshold breached by %d container(s):\n", len(breaches))
		for _, b := range breaches {
			fprintf(stderr, "  %s\n", b)
		}
		return ExitThreshold
	}
	return ExitOK
}

func newFlagSet(stderr io.Writer) (*options, *flag.FlagSet) {
	o := &options{
		lookback:   durationFlag(7 * 24 * time.Hour),
		step:       durationFlag(5 * time.Minute),
		rateWindow: durationFlag(5 * time.Minute),
		minData:    durationFlag(24 * time.Hour),
		minCPU:     quantityFlag{resource.MustParse("10m")},
		minMemory:  quantityFlag{resource.MustParse("32Mi")},
	}
	def := recommend.DefaultPolicy()
	price := recommend.DefaultPricing()
	fs := flag.NewFlagSet("kube-rightsizer", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fprintf(stderr, "%s", `kube-rightsizer recommends CPU/memory requests and limits for Deployments,
StatefulSets and DaemonSets from Prometheus (cAdvisor) usage history.

Usage:
  kube-rightsizer --prometheus-url URL [flags]

Exit codes: 0 ok, 1 runtime error, 2 usage error, 3 CI threshold breached.
The Prometheus bearer token is read from --prometheus-token-file or $`+TokenEnv+`.

Flags:
`)
		fs.PrintDefaults()
	}

	fs.StringVar(&o.promURL, "prometheus-url", "", "Prometheus base URL, e.g. http://prometheus.monitoring:9090 (required)")
	fs.StringVar(&o.promTokenFile, "prometheus-token-file", "", "file containing a bearer token for Prometheus")
	fs.StringVar(&o.promCAFile, "prometheus-ca-file", "", "PEM CA bundle to verify Prometheus' TLS certificate")
	fs.BoolVar(&o.promInsecure, "prometheus-insecure-skip-verify", false, "skip TLS verification for Prometheus (lab use only)")
	fs.StringVar(&o.kubeconfig, "kubeconfig", "", "path to a kubeconfig (default: $KUBECONFIG, ~/.kube/config, then in-cluster)")
	fs.StringVar(&o.kubeContext, "context", "", "kubeconfig context to use")
	fs.BoolVar(&o.inCluster, "in-cluster", false, "use the pod's service account instead of a kubeconfig")

	fs.Var(&o.namespaces, "namespace", "namespace to analyse; repeatable or comma-separated (default: all)")
	fs.Var(&o.excludeNamespaces, "exclude-namespace", "namespace to skip; repeatable or comma-separated")
	fs.StringVar(&o.selector, "selector", "", "label selector for workloads, e.g. team=payments")
	fs.StringVar(&o.kinds, "kinds", "deployment,statefulset,daemonset", "workload kinds to analyse")
	fs.StringVar(&o.extraSelector, "prometheus-selector", "", `extra PromQL label matchers, e.g. cluster="prod"`)

	fs.Var(&o.lookback, "lookback", "history to analyse (Prometheus duration, e.g. 7d, 336h)")
	fs.Var(&o.step, "step", "query resolution")
	fs.Var(&o.rateWindow, "rate-window", "rate() window for CPU; at least 2x the scrape interval")
	fs.Var(&o.minData, "min-data", "minimum observed history before recommending anything")
	fs.Float64Var(&o.cpuPct, "cpu-percentile", def.CPUPercentile, "CPU usage percentile to size the request on")
	fs.Float64Var(&o.memPct, "memory-percentile", def.MemoryPercentile, "memory usage percentile; 100 means the observed peak")
	fs.Float64Var(&o.cpuHeadroomPct, "cpu-headroom-pct", def.CPUHeadroom*100, "headroom added on top of the CPU percentile, in percent")
	fs.Float64Var(&o.memHeadroomPct, "memory-headroom-pct", def.MemoryHeadroom*100, "headroom added on top of the memory percentile, in percent")
	fs.Var(&o.minCPU, "min-cpu", "never recommend a CPU request below this")
	fs.Var(&o.minMemory, "min-memory", "never recommend a memory request below this")
	fs.Float64Var(&o.tolerancePct, "tolerance-pct", def.Tolerance*100, "keep the current request if the change is within this percent")
	fs.StringVar(&o.cpuLimit, "cpu-limit", string(def.CPULimit), "CPU limit policy: keep, unset or request")
	fs.StringVar(&o.memLimit, "memory-limit", string(def.MemoryLimit), "memory limit policy: request, keep or unset")

	fs.Float64Var(&o.priceCPU, "price-vcpu-hour", price.VCPUHour, "price of one requested vCPU per hour (for the estimate)")
	fs.Float64Var(&o.priceMem, "price-gib-hour", price.GiBHour, "price of one requested GiB of memory per hour (for the estimate)")
	fs.Float64Var(&o.hours, "hours-per-month", price.HoursPerMonth, "hours in a month for the estimate")
	fs.StringVar(&o.currency, "currency", price.Currency, "currency label for the estimate")

	fs.StringVar(&o.output, "output", "table", "output format: table, json, markdown, kustomize or kubectl")
	fs.StringVar(&o.output, "o", "table", "shorthand for --output")
	fs.Float64Var(&o.failOverPct, "fail-over-pct", 0, "exit 3 if any request is over-provisioned by more than this percent (0 disables)")
	fs.Float64Var(&o.failUnderPct, "fail-under-pct", 0, "exit 3 if any request is under-provisioned by more than this percent (0 disables)")
	fs.StringVar(&o.failMinConfidence, "fail-min-confidence", "medium", "only containers with at least this confidence count towards --fail-*-pct")
	fs.DurationVar(&o.timeout, "timeout", 2*time.Minute, "overall timeout")
	fs.BoolVar(&o.showVersion, "version", false, "print the version and exit")
	return o, fs
}

func (o *options) settings(now time.Time) (analyze.Settings, report.Format, recommend.Confidence, error) {
	var zero analyze.Settings
	if o.promURL == "" {
		return zero, "", "", errors.New("--prometheus-url is required")
	}
	format := report.Format(strings.ToLower(o.output))
	valid := false
	for _, f := range report.Formats {
		valid = valid || f == format
	}
	if !valid {
		return zero, "", "", fmt.Errorf("unknown --output %q", o.output)
	}
	var kinds []kube.Kind
	for _, k := range splitList(o.kinds) {
		kind, err := kube.ParseKind(k)
		if err != nil {
			return zero, "", "", err
		}
		kinds = append(kinds, kind)
	}
	cpuLimit, err := recommend.ParseLimitMode(o.cpuLimit)
	if err != nil {
		return zero, "", "", fmt.Errorf("--cpu-limit: %w", err)
	}
	memLimit, err := recommend.ParseLimitMode(o.memLimit)
	if err != nil {
		return zero, "", "", fmt.Errorf("--memory-limit: %w", err)
	}
	failMin, err := recommend.ParseConfidence(o.failMinConfidence)
	if err != nil {
		return zero, "", "", fmt.Errorf("--fail-min-confidence: %w", err)
	}
	if o.failOverPct < 0 || o.failUnderPct < 0 {
		return zero, "", "", errors.New("--fail-over-pct and --fail-under-pct must not be negative")
	}
	if o.timeout <= 0 {
		return zero, "", "", errors.New("--timeout must be positive")
	}

	def := recommend.DefaultPolicy()
	p := recommend.Policy{
		CPUPercentile:    o.cpuPct,
		MemoryPercentile: o.memPct,
		CPUHeadroom:      o.cpuHeadroomPct / 100,
		MemoryHeadroom:   o.memHeadroomPct / 100,
		MinCPUMilli:      o.minCPU.q.MilliValue(),
		MinMemoryBytes:   o.minMemory.q.Value(),
		CPUStepMilli:     def.CPUStepMilli,
		MemoryStepBytes:  def.MemoryStepBytes,
		Tolerance:        o.tolerancePct / 100,
		CPULimit:         cpuLimit,
		MemoryLimit:      memLimit,
		Lookback:         time.Duration(o.lookback),
		Step:             time.Duration(o.step),
		MinDataSpan:      time.Duration(o.minData),
	}
	if err := p.Validate(); err != nil {
		return zero, "", "", err
	}
	pricing := recommend.Pricing{VCPUHour: o.priceCPU, GiBHour: o.priceMem, HoursPerMonth: o.hours, Currency: o.currency}
	if err := pricing.Validate(); err != nil {
		return zero, "", "", err
	}
	if time.Duration(o.rateWindow) <= 0 {
		return zero, "", "", errors.New("--rate-window must be positive")
	}
	return analyze.Settings{
		Policy:        p,
		Pricing:       pricing,
		RateWindow:    time.Duration(o.rateWindow),
		ExtraSelector: o.extraSelector,
		Discover: kube.Options{
			Namespaces:        o.namespaces,
			ExcludeNamespaces: o.excludeNamespaces,
			Selector:          o.selector,
			Kinds:             kinds,
		},
		Now: now,
	}, format, failMin, nil
}

// Gate returns one line per container whose request is over- or
// under-provisioned beyond the thresholds. Only containers with a
// recommendation of at least minConf confidence are considered, so missing
// data never fails a build by itself.
func Gate(rep *report.Report, overPct, underPct float64, minConf recommend.Confidence) []string {
	var out []string
	if overPct <= 0 && underPct <= 0 {
		return nil
	}
	for _, w := range rep.Workloads {
		for _, c := range w.Containers {
			if recommend.Confidence(c.Confidence).Rank() < minConf.Rank() {
				continue
			}
			for _, r := range []struct {
				name string
				v    *float64
			}{{"cpu", c.OverProvisionPct.CPU}, {"memory", c.OverProvisionPct.Memory}} {
				if r.v == nil {
					continue
				}
				switch {
				case overPct > 0 && *r.v > overPct:
					out = append(out, fmt.Sprintf("%s/%s %s: %s request over-provisioned by %.1f%% (limit %g%%)", w.Namespace, w.Ref(), c.Name, r.name, *r.v, overPct))
				case underPct > 0 && -*r.v > underPct:
					out = append(out, fmt.Sprintf("%s/%s %s: %s request under-provisioned by %.1f%% (limit %g%%)", w.Namespace, w.Ref(), c.Name, r.name, -*r.v, underPct))
				}
			}
		}
	}
	return out
}

// fprintf writes diagnostics. A failed write to stdout/stderr has nowhere
// better to be reported, so the error is deliberately dropped.
func fprintf(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

// listFlag accepts repeated and comma-separated values.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	*l = append(*l, splitList(v)...)
	return nil
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// durationFlag accepts Prometheus-style durations such as 7d or 1w.
type durationFlag time.Duration

func (d *durationFlag) String() string { return model.Duration(*d).String() }
func (d *durationFlag) Set(v string) error {
	md, err := model.ParseDuration(v)
	if err != nil {
		return err
	}
	if md <= 0 {
		return errors.New("must be positive")
	}
	*d = durationFlag(md)
	return nil
}

// quantityFlag accepts Kubernetes quantities such as 10m or 32Mi.
type quantityFlag struct{ q resource.Quantity }

func (f *quantityFlag) String() string { return f.q.String() }
func (f *quantityFlag) Set(v string) error {
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return err
	}
	if q.Sign() <= 0 {
		return errors.New("must be positive")
	}
	f.q = q
	return nil
}
