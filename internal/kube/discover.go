// Package kube discovers workloads (Deployments, StatefulSets, DaemonSets)
// and their per-container requests and limits from the Kubernetes API, and
// knows how to tell which pod names belong to which workload.
package kube

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
)

// Kind is a supported workload kind.
type Kind string

const (
	Deployment  Kind = "Deployment"
	StatefulSet Kind = "StatefulSet"
	DaemonSet   Kind = "DaemonSet"
)

// AllKinds lists every supported kind in the order pods are matched.
var AllKinds = []Kind{Deployment, StatefulSet, DaemonSet}

// ParseKind accepts kind names case-insensitively, singular or plural.
func ParseKind(s string) (Kind, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "deployment", "deployments", "deploy":
		return Deployment, nil
	case "statefulset", "statefulsets", "sts":
		return StatefulSet, nil
	case "daemonset", "daemonsets", "ds":
		return DaemonSet, nil
	}
	return "", fmt.Errorf("unsupported kind %q (want deployment, statefulset or daemonset)", s)
}

// Container is one regular container of a workload's pod template.
type Container struct {
	Name    string
	Current recommend.Current
}

// Workload is a pod-owning controller and the containers it runs.
type Workload struct {
	Kind       Kind
	Namespace  string
	Name       string
	Replicas   int32
	Containers []Container
	// HPA is the name of a HorizontalPodAutoscaler targeting this workload,
	// if any. Changing requests changes how utilisation-based HPAs scale.
	HPA string

	podPattern *regexp.Regexp
}

// OwnsPod reports whether a pod name was created by this workload.
//
// Matching is done on names rather than owner references because the usage
// history in Prometheus includes pods that no longer exist (previous
// rollouts, rescheduled pods), so they cannot be looked up in the API.
func (w Workload) OwnsPod(pod string) bool {
	return w.podPattern != nil && w.podPattern.MatchString(pod)
}

// Ref returns "kind/name" in lower case, as kubectl writes it.
func (w Workload) Ref() string {
	return strings.ToLower(string(w.Kind)) + "/" + w.Name
}

// Options narrows discovery.
type Options struct {
	Namespaces        []string // empty means all namespaces
	ExcludeNamespaces []string
	Selector          string // label selector applied to the workloads
	Kinds             []Kind // empty means all kinds
}

// Discover lists workloads. Warnings are non-fatal problems (for example no
// permission to read HPAs).
func Discover(ctx context.Context, cs kubernetes.Interface, opts Options) ([]Workload, []string, error) {
	kinds := opts.Kinds
	if len(kinds) == 0 {
		kinds = AllKinds
	}
	namespaces := opts.Namespaces
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}
	list := metav1.ListOptions{LabelSelector: opts.Selector}

	var out []Workload
	var warnings []string
	for _, ns := range namespaces {
		var nsWorkloads []Workload
		if slices.Contains(kinds, Deployment) {
			deps, err := cs.AppsV1().Deployments(ns).List(ctx, list)
			if err != nil {
				return nil, nil, fmt.Errorf("listing deployments: %w", err)
			}
			hashes, err := replicaSetHashes(ctx, cs, ns)
			if err != nil {
				return nil, nil, err
			}
			for i := range deps.Items {
				d := &deps.Items[i]
				nsWorkloads = append(nsWorkloads, Workload{
					Kind: Deployment, Namespace: d.Namespace, Name: d.Name,
					Replicas:   replicasOrOne(d.Spec.Replicas),
					Containers: containers(d.Spec.Template.Spec),
					podPattern: deploymentPattern(d.Name, hashes[string(d.UID)]),
				})
			}
		}
		if slices.Contains(kinds, StatefulSet) {
			sts, err := cs.AppsV1().StatefulSets(ns).List(ctx, list)
			if err != nil {
				return nil, nil, fmt.Errorf("listing statefulsets: %w", err)
			}
			for i := range sts.Items {
				s := &sts.Items[i]
				nsWorkloads = append(nsWorkloads, Workload{
					Kind: StatefulSet, Namespace: s.Namespace, Name: s.Name,
					Replicas:   replicasOrOne(s.Spec.Replicas),
					Containers: containers(s.Spec.Template.Spec),
					podPattern: regexp.MustCompile("^" + regexp.QuoteMeta(s.Name) + `-[0-9]+$`),
				})
			}
		}
		if slices.Contains(kinds, DaemonSet) {
			dss, err := cs.AppsV1().DaemonSets(ns).List(ctx, list)
			if err != nil {
				return nil, nil, fmt.Errorf("listing daemonsets: %w", err)
			}
			for i := range dss.Items {
				d := &dss.Items[i]
				nsWorkloads = append(nsWorkloads, Workload{
					Kind: DaemonSet, Namespace: d.Namespace, Name: d.Name,
					Replicas:   d.Status.DesiredNumberScheduled,
					Containers: containers(d.Spec.Template.Spec),
					podPattern: regexp.MustCompile("^" + regexp.QuoteMeta(d.Name) + `-[a-z0-9]{5}$`),
				})
			}
		}
		if len(nsWorkloads) > 0 {
			if w := attachHPAs(ctx, cs, ns, nsWorkloads); w != "" {
				warnings = append(warnings, w)
			}
		}
		out = append(out, nsWorkloads...)
	}

	out = slices.DeleteFunc(out, func(w Workload) bool {
		return slices.Contains(opts.ExcludeNamespaces, w.Namespace)
	})
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Kind != b.Kind {
			return kindOrder(a.Kind) < kindOrder(b.Kind)
		}
		return a.Name < b.Name
	})
	return out, warnings, nil
}

func kindOrder(k Kind) int {
	return slices.Index(AllKinds, k)
}

func replicasOrOne(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

// replicaSetHashes maps a Deployment UID to the pod-template-hash values of
// the ReplicaSets it owns (current and retained history).
func replicaSetHashes(ctx context.Context, cs kubernetes.Interface, ns string) (map[string][]string, error) {
	rss, err := cs.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing replicasets: %w", err)
	}
	out := map[string][]string{}
	for i := range rss.Items {
		rs := &rss.Items[i]
		hash := rs.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
		if hash == "" {
			continue
		}
		for _, ref := range rs.OwnerReferences {
			if ref.Kind == "Deployment" && ref.Controller != nil && *ref.Controller {
				out[string(ref.UID)] = append(out[string(ref.UID)], hash)
			}
		}
	}
	return out, nil
}

// deploymentPattern matches "<name>-<pod-template-hash>-<5 chars>". When the
// ReplicaSet hashes are known they are matched exactly, which avoids a
// Deployment called "web" claiming pods of one called "web-api"; otherwise a
// generic hash shape is used.
func deploymentPattern(name string, hashes []string) *regexp.Regexp {
	hashExpr := `[a-z0-9]{1,10}`
	if len(hashes) > 0 {
		quoted := make([]string, len(hashes))
		for i, h := range hashes {
			quoted[i] = regexp.QuoteMeta(h)
		}
		sort.Strings(quoted)
		hashExpr = "(?:" + strings.Join(quoted, "|") + ")"
	}
	return regexp.MustCompile("^" + regexp.QuoteMeta(name) + "-" + hashExpr + `-[a-z0-9]{5}$`)
}

func containers(spec corev1.PodSpec) []Container {
	out := make([]Container, 0, len(spec.Containers))
	for _, c := range spec.Containers {
		out = append(out, Container{
			Name: c.Name,
			Current: recommend.Current{
				Requests: toResources(c.Resources.Requests),
				Limits:   toResources(c.Resources.Limits),
			},
		})
	}
	return out
}

func toResources(rl corev1.ResourceList) recommend.Resources {
	var r recommend.Resources
	if q, ok := rl[corev1.ResourceCPU]; ok {
		r.CPUMilli = q.MilliValue()
	}
	if q, ok := rl[corev1.ResourceMemory]; ok {
		r.MemoryBytes = q.Value()
	}
	return r
}

// attachHPAs records which workloads are targeted by an HPA. Failing to read
// HPAs is not fatal; it is returned as a warning.
func attachHPAs(ctx context.Context, cs kubernetes.Interface, ns string, ws []Workload) string {
	hpas, err := cs.AutoscalingV2().HorizontalPodAutoscalers(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		where := ns
		if where == "" {
			where = "all namespaces"
		}
		return fmt.Sprintf("could not list HorizontalPodAutoscalers in %s, HPA detection skipped: %v", where, err)
	}
	for i := range hpas.Items {
		h := &hpas.Items[i]
		for j := range ws {
			w := &ws[j]
			if w.Namespace == h.Namespace && string(w.Kind) == h.Spec.ScaleTargetRef.Kind && w.Name == h.Spec.ScaleTargetRef.Name {
				w.HPA = h.Name
			}
		}
	}
	return ""
}
