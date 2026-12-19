package kube

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Aleem8088/kube-rightsizer/internal/recommend"
)

func ptr[T any](v T) *T { return &v }

func podSpec(containers ...corev1.Container) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: containers}}
}

func container(name, cpuReq, memReq, cpuLim, memLim string) corev1.Container {
	c := corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}}
	set := func(rl corev1.ResourceList, n corev1.ResourceName, v string) {
		if v != "" {
			rl[n] = resource.MustParse(v)
		}
	}
	set(c.Resources.Requests, corev1.ResourceCPU, cpuReq)
	set(c.Resources.Requests, corev1.ResourceMemory, memReq)
	set(c.Resources.Limits, corev1.ResourceCPU, cpuLim)
	set(c.Resources.Limits, corev1.ResourceMemory, memLim)
	return c
}

func fixtures() []runtime.Object {
	web := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: types.UID("uid-web"), Labels: map[string]string{"team": "a"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr[int32](3),
			Template: podSpec(
				container("app", "500m", "512Mi", "1", "1Gi"),
				container("proxy", "100m", "64Mi", "", ""),
			),
		},
	}
	webAPI := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web-api", Namespace: "shop", UID: types.UID("uid-web-api"), Labels: map[string]string{"team": "b"}},
		Spec:       appsv1.DeploymentSpec{Template: podSpec(container("api", "1", "1Gi", "", ""))}, // nil replicas => 1
	}
	rs := func(name, hash, ownerUID string) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "shop",
			Labels:          map[string]string{"pod-template-hash": hash},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "x", UID: types.UID(ownerUID), Controller: ptr(true)}},
		}}
	}
	db := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop", Labels: map[string]string{"team": "a"}},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr[int32](2), Template: podSpec(container("postgres", "2", "4Gi", "", "4Gi"))},
	}
	agent := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "ops"},
		Spec:       appsv1.DaemonSetSpec{Template: podSpec(container("agent", "50m", "128Mi", "", ""))},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 4},
	}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "web-hpa", Namespace: "shop"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "web", APIVersion: "apps/v1"},
			MaxReplicas:    10,
		},
	}
	return []runtime.Object{
		web, webAPI, db, agent, hpa,
		rs("web-7c9d8b6f4", "7c9d8b6f4", "uid-web"),
		rs("web-5f6b7c8d9", "5f6b7c8d9", "uid-web"),
		rs("web-api-6d5c4b3a2", "6d5c4b3a2", "uid-web-api"),
	}
}

func find(t *testing.T, ws []Workload, kind Kind, name string) Workload {
	t.Helper()
	for _, w := range ws {
		if w.Kind == kind && w.Name == name {
			return w
		}
	}
	t.Fatalf("workload %s/%s not found in %d workloads", kind, name, len(ws))
	return Workload{}
}

func TestDiscoverAllKinds(t *testing.T) {
	cs := fake.NewClientset(fixtures()...)
	ws, warnings, err := Discover(context.Background(), cs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	var refs []string
	for _, w := range ws {
		refs = append(refs, w.Namespace+"/"+w.Ref())
	}
	want := []string{"ops/daemonset/agent", "shop/deployment/web", "shop/deployment/web-api", "shop/statefulset/db"}
	if !slices.Equal(refs, want) {
		t.Fatalf("workloads = %v, want %v (sorted by namespace, kind, name)", refs, want)
	}

	web := find(t, ws, Deployment, "web")
	if web.Replicas != 3 || web.HPA != "web-hpa" || len(web.Containers) != 2 {
		t.Errorf("web = replicas %d, hpa %q, %d containers", web.Replicas, web.HPA, len(web.Containers))
	}
	wantApp := recommend.Current{
		Requests: recommend.Resources{CPUMilli: 500, MemoryBytes: 512 * recommend.Mi},
		Limits:   recommend.Resources{CPUMilli: 1000, MemoryBytes: 1024 * recommend.Mi},
	}
	if web.Containers[0].Name != "app" || web.Containers[0].Current != wantApp {
		t.Errorf("web/app = %+v, want %+v", web.Containers[0], wantApp)
	}
	if got := web.Containers[1].Current.Limits; got != (recommend.Resources{}) {
		t.Errorf("proxy limits should be unset, got %+v", got)
	}
	if r := find(t, ws, Deployment, "web-api").Replicas; r != 1 {
		t.Errorf("nil replicas should default to 1, got %d", r)
	}
	if r := find(t, ws, StatefulSet, "db").Replicas; r != 2 {
		t.Errorf("db replicas = %d", r)
	}
	if r := find(t, ws, DaemonSet, "agent").Replicas; r != 4 {
		t.Errorf("daemonset replicas should come from desiredNumberScheduled, got %d", r)
	}
}

func TestOwnsPod(t *testing.T) {
	ws, _, err := Discover(context.Background(), fake.NewClientset(fixtures()...), Options{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		kind Kind
		name string
		pod  string
		want bool
	}{
		{Deployment, "web", "web-7c9d8b6f4-x2k9p", true},
		{Deployment, "web", "web-5f6b7c8d9-abcde", true}, // older ReplicaSet
		{Deployment, "web", "web-api-6d5c4b3a2-qwert", false},
		{Deployment, "web", "web-zzzzzzzzz-abcde", false}, // unknown hash
		{Deployment, "web-api", "web-api-6d5c4b3a2-qwert", true},
		{StatefulSet, "db", "db-0", true},
		{StatefulSet, "db", "db-12", true},
		{StatefulSet, "db", "db-backup-0", false},
		{DaemonSet, "agent", "agent-7xq2m", true},
		{DaemonSet, "agent", "agent-7xq2m-extra", false},
	}
	for _, tt := range tests {
		w := find(t, ws, tt.kind, tt.name)
		if got := w.OwnsPod(tt.pod); got != tt.want {
			t.Errorf("%s/%s owns %q = %v, want %v", tt.kind, tt.name, tt.pod, got, tt.want)
		}
	}
}

func TestDeploymentPatternWithoutReplicaSets(t *testing.T) {
	p := deploymentPattern("web", nil)
	if !p.MatchString("web-7c9d8b6f4-x2k9p") {
		t.Error("generic pattern should match a normal pod name")
	}
	if p.MatchString("web-api-6d5c4b3a2-qwert") {
		t.Error("generic pattern should not match pods of web-api")
	}
}

func TestDiscoverFilters(t *testing.T) {
	cs := fake.NewClientset(fixtures()...)
	tests := []struct {
		name string
		opts Options
		want []string
	}{
		{"namespace", Options{Namespaces: []string{"ops"}}, []string{"agent"}},
		{"exclude namespace", Options{ExcludeNamespaces: []string{"shop"}}, []string{"agent"}},
		{"kinds", Options{Kinds: []Kind{StatefulSet}}, []string{"db"}},
		{"selector", Options{Selector: "team=a"}, []string{"web", "db"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws, _, err := Discover(context.Background(), cs, tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, w := range ws {
				names = append(names, w.Name)
			}
			if !slices.Equal(names, tt.want) {
				t.Errorf("got %v, want %v", names, tt.want)
			}
		})
	}
}

func TestDiscoverHPAForbiddenIsAWarning(t *testing.T) {
	cs := fake.NewClientset(fixtures()...)
	cs.PrependReactor("list", "horizontalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	ws, warnings, err := Discover(context.Background(), cs, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 4 {
		t.Errorf("got %d workloads, want 4", len(ws))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "HPA detection skipped") {
		t.Errorf("warnings = %v", warnings)
	}
}

func TestDiscoverListErrorIsFatal(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("list", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	if _, _, err := Discover(context.Background(), cs, Options{}); err == nil || !strings.Contains(err.Error(), "statefulsets") {
		t.Fatalf("expected statefulset list error, got %v", err)
	}
}

func TestParseKind(t *testing.T) {
	for in, want := range map[string]Kind{
		"deployment": Deployment, "Deployments": Deployment, "deploy": Deployment,
		"statefulset": StatefulSet, "sts": StatefulSet,
		"DaemonSet": DaemonSet, "ds": DaemonSet,
	} {
		if got, err := ParseKind(in); err != nil || got != want {
			t.Errorf("ParseKind(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseKind("cronjob"); err == nil {
		t.Error("cronjob should be rejected")
	}
}
