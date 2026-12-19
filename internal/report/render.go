package report

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"sigs.k8s.io/yaml"
)

func renderJSON(w io.Writer, r *Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// change renders "cur -> rec", or a single value when nothing changes.
func change(cur, rec, arrow string) string {
	if cur == "" {
		cur = "-"
	}
	if rec == "" {
		rec = "-"
	}
	if cur == rec {
		return cur
	}
	return cur + arrow + rec
}

func money(v float64) string { return fmt.Sprintf("%.2f", v) }

func hasRecommendation(c *Container) bool {
	return c.Status == "resize" || c.Status == "ok"
}

func renderTable(w io.Writer, r *Report) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	p := &printer{w: tw}
	p.printf("NAMESPACE\tWORKLOAD\tCONTAINER\tREPLICAS\tCPU REQ\tCPU LIM\tMEM REQ\tMEM LIM\tCONFIDENCE\tEST. SAVING/MO\tSTATUS\n")
	for _, wl := range r.Workloads {
		for _, c := range wl.Containers {
			saving := "-"
			if hasRecommendation(c) {
				saving = money(c.MonthlySavingEstimate)
			}
			p.printf("%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				wl.Namespace, wl.Ref(), c.Name, wl.Replicas,
				change(c.Current.Requests.CPU, c.Recommended.Requests.CPU, " -> "),
				change(c.Current.Limits.CPU, c.Recommended.Limits.CPU, " -> "),
				change(c.Current.Requests.Memory, c.Recommended.Requests.Memory, " -> "),
				change(c.Current.Limits.Memory, c.Recommended.Limits.Memory, " -> "),
				c.Confidence, saving, c.Status)
		}
	}
	if p.err != nil {
		return p.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	p = &printer{w: w}
	s := r.Summary
	cur := r.Pricing.Currency
	p.printf("\n%d workloads, %d containers: %d resize, %d ok, %d insufficient-data, %d no-data\n",
		s.Workloads, s.Containers, s.Resize, s.OK, s.InsufficientData, s.NoData)
	p.printf("Estimated monthly cost of requests: %s -> %s %s (saving %s %s)\n",
		money(s.CurrentMonthlyCostEstimate), money(s.RecommendedMonthlyCostEstimate), cur, money(s.MonthlySavingEstimate), cur)
	p.printf("Prices: %g %s/vCPU-hour, %g %s/GiB-hour, %g hours/month. %s\n",
		r.Pricing.VCPUHour, cur, r.Pricing.GiBHour, cur, r.Pricing.HoursPerMonth, EstimateNote)
	notes := collectNotes(r)
	if len(notes) > 0 {
		p.printf("\nNotes:\n")
		for _, n := range notes {
			p.printf("  %s\n", n)
		}
	}
	return p.err
}

// printer remembers the first write error so rendering code can stay linear.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, a ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

// bprintf formats into a strings.Builder, whose writes cannot fail.
func bprintf(b *strings.Builder, format string, a ...any) {
	_, _ = fmt.Fprintf(b, format, a...)
}

func collectNotes(r *Report) []string {
	var out []string
	for _, wl := range r.Workloads {
		for _, c := range wl.Containers {
			for _, n := range c.Notes {
				out = append(out, fmt.Sprintf("%s/%s %s: %s", wl.Namespace, wl.Ref(), c.Name, n))
			}
		}
	}
	return out
}

func renderMarkdown(w io.Writer, r *Report) error {
	var b strings.Builder
	cur := r.Pricing.Currency
	b.WriteString("### kube-rightsizer report\n\n")
	bprintf(&b, "Window: last %s at %s resolution, ending %s UTC. Policy: CPU p%g + %g%%, memory %s + %g%%, floors %s CPU / %s memory.\n\n",
		r.Window.Lookback, r.Window.Step, r.Window.End.UTC().Format("2006-01-02 15:04"),
		r.Policy.CPUPercentile, r.Policy.CPUHeadroomPct, memPercentileLabel(r.Policy.MemoryPercentile), r.Policy.MemoryHeadroomPct,
		r.Policy.MinCPU, r.Policy.MinMemory)

	var resize, other []string
	for _, wl := range r.Workloads {
		for _, c := range wl.Containers {
			ref := fmt.Sprintf("`%s/%s`", wl.Namespace, wl.Ref())
			if c.Changed() {
				resize = append(resize, fmt.Sprintf("| %s | %s | %d | %s | %s | %s | %s | %s | %s |",
					ref, c.Name, wl.Replicas,
					change(c.Current.Requests.CPU, c.Recommended.Requests.CPU, " → "),
					change(c.Current.Limits.CPU, c.Recommended.Limits.CPU, " → "),
					change(c.Current.Requests.Memory, c.Recommended.Requests.Memory, " → "),
					change(c.Current.Limits.Memory, c.Recommended.Limits.Memory, " → "),
					c.Confidence, money(c.MonthlySavingEstimate)))
				continue
			}
			reason := c.Status
			if len(c.Notes) > 0 {
				reason += ": " + strings.Join(c.Notes, "; ")
			}
			other = append(other, fmt.Sprintf("- %s %s (%s)", ref, c.Name, reason))
		}
	}

	if len(resize) == 0 {
		b.WriteString("No changes recommended.\n\n")
	} else {
		bprintf(&b, "| Workload | Container | Replicas | CPU request | CPU limit | Memory request | Memory limit | Confidence | Est. saving / month (%s) |\n", cur)
		b.WriteString("|---|---|--:|---|---|---|---|---|--:|\n")
		for _, l := range resize {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n")
	}
	s := r.Summary
	bprintf(&b, "**Estimated saving: %s %s / month** (requests cost %s → %s).\n\n",
		money(s.MonthlySavingEstimate), cur, money(s.CurrentMonthlyCostEstimate), money(s.RecommendedMonthlyCostEstimate))
	if len(other) > 0 {
		bprintf(&b, "<details><summary>%d container(s) without a change</summary>\n\n", len(other))
		for _, l := range other {
			b.WriteString(l + "\n")
		}
		b.WriteString("\n</details>\n\n")
	}
	var notes []string
	for _, wl := range r.Workloads {
		for _, c := range wl.Containers {
			if !c.Changed() {
				continue
			}
			for _, n := range c.Notes {
				notes = append(notes, fmt.Sprintf("- `%s/%s` %s: %s", wl.Namespace, wl.Ref(), c.Name, n))
			}
		}
	}
	if len(notes) > 0 {
		b.WriteString("Notes:\n\n")
		for _, n := range notes {
			b.WriteString(n + "\n")
		}
		b.WriteString("\n")
	}
	bprintf(&b, "> %s Prices used: %g %s/vCPU-hour, %g %s/GiB-hour, %g hours/month.\n",
		EstimateNote, r.Pricing.VCPUHour, cur, r.Pricing.GiBHour, cur, r.Pricing.HoursPerMonth)
	_, err := io.WriteString(w, b.String())
	return err
}

func memPercentileLabel(p float64) string {
	if p >= 100 {
		return "peak"
	}
	return fmt.Sprintf("p%g", p)
}

// patchContainer is one entry of spec.template.spec.containers in a
// strategic-merge patch. Containers merge by name.
type patchContainer struct {
	Name      string         `json:"name"`
	Resources map[string]any `json:"resources"`
}

func containerPatch(c *Container) patchContainer {
	res := map[string]any{
		"requests": map[string]any{"cpu": c.Recommended.Requests.CPU, "memory": c.Recommended.Requests.Memory},
	}
	limits := map[string]any{}
	setLimit := func(key, cur, rec string) {
		if cur == rec {
			return
		}
		if rec == "" {
			limits[key] = nil // null deletes the key in a strategic-merge patch
			return
		}
		limits[key] = rec
	}
	setLimit("cpu", c.Current.Limits.CPU, c.Recommended.Limits.CPU)
	setLimit("memory", c.Current.Limits.Memory, c.Recommended.Limits.Memory)
	if len(limits) > 0 {
		res["limits"] = limits
	}
	return patchContainer{Name: c.Name, Resources: res}
}

func renderKustomize(w io.Writer, r *Report) error {
	first := true
	for _, wl := range r.Workloads {
		var containers []patchContainer
		var comments []string
		var saving float64
		for _, c := range wl.Containers {
			if !c.Changed() {
				continue
			}
			containers = append(containers, containerPatch(c))
			saving += c.MonthlySavingEstimate
			comments = append(comments, fmt.Sprintf("# %s: confidence %s, %s", c.Name, c.Confidence, observedSummary(c, r.Policy)))
		}
		if len(containers) == 0 {
			continue
		}
		doc := map[string]any{
			"apiVersion": "apps/v1",
			"kind":       wl.Kind,
			"metadata":   map[string]any{"name": wl.Name, "namespace": wl.Namespace},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
				"containers": containers,
			}}},
		}
		out, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if !first {
			if _, err := io.WriteString(w, "---\n"); err != nil {
				return err
			}
		}
		first = false
		header := fmt.Sprintf("# kube-rightsizer: %s/%s, estimated saving %s %s/month (estimate)\n%s\n",
			wl.Namespace, wl.Ref(), money(saving), r.Pricing.Currency, strings.Join(comments, "\n"))
		if _, err := io.WriteString(w, header+string(out)); err != nil {
			return err
		}
	}
	if first {
		_, err := io.WriteString(w, "# kube-rightsizer: no changes recommended\n")
		return err
	}
	return nil
}

func observedSummary(c *Container, p Policy) string {
	if c.Observed == nil {
		return "no usage data"
	}
	return fmt.Sprintf("observed cpu p%g %.1fm, memory %s %.1fMi",
		p.CPUPercentile, c.Observed.CPUMillicores, memPercentileLabel(p.MemoryPercentile), c.Observed.MemoryBytes/(1<<20))
}

func renderKubectl(w io.Writer, r *Report) error {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Generated by kube-rightsizer. Review before running: each command triggers a rollout.\nset -e\n")
	n := 0
	for _, wl := range r.Workloads {
		for _, c := range wl.Containers {
			if !c.Changed() {
				continue
			}
			n++
			bprintf(&b, "\n# %s/%s %s: confidence %s, estimated saving %s %s/month (estimate)\n",
				wl.Namespace, wl.Ref(), c.Name, c.Confidence, money(c.MonthlySavingEstimate), r.Pricing.Currency)
			var limits []string
			for _, l := range []struct{ key, cur, rec string }{
				{"cpu", c.Current.Limits.CPU, c.Recommended.Limits.CPU},
				{"memory", c.Current.Limits.Memory, c.Recommended.Limits.Memory},
			} {
				switch {
				case l.cur == l.rec:
				case l.rec == "":
					bprintf(&b, "# note: kubectl set resources cannot remove the %s limit (%s); use -o kustomize for that\n", l.key, l.cur)
				default:
					limits = append(limits, l.key+"="+l.rec)
				}
			}
			bprintf(&b, "kubectl -n %s set resources %s -c %s --requests=cpu=%s,memory=%s",
				shellQuote(wl.Namespace), shellQuote(wl.Ref()), shellQuote(c.Name), c.Recommended.Requests.CPU, c.Recommended.Requests.Memory)
			if len(limits) > 0 {
				bprintf(&b, " --limits=%s", strings.Join(limits, ","))
			}
			b.WriteString("\n")
		}
	}
	if n == 0 {
		b.WriteString("\n# no changes recommended\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// shellQuote quotes s for POSIX sh if it contains anything unusual.
// Kubernetes names are DNS labels, so in practice this is a no-op, but the
// output is meant to be executed so it is cheap insurance.
func shellQuote(s string) string {
	safe := true
	for _, r := range s {
		isAlnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !isAlnum && !strings.ContainsRune("-._/", r) {
			safe = false
			break
		}
	}
	if safe && s != "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
