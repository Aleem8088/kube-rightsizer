package kube

import (
	"fmt"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ClientOptions selects how to authenticate to the API server.
type ClientOptions struct {
	Kubeconfig string // explicit path; empty uses KUBECONFIG / ~/.kube/config
	Context    string // kubeconfig context override
	InCluster  bool   // force the pod's service account
	UserAgent  string
}

// NewClient builds a clientset. Without an explicit kubeconfig or
// --in-cluster it follows kubectl's loading rules and falls back to the
// in-cluster service account when no kubeconfig exists.
func NewClient(o ClientOptions) (kubernetes.Interface, error) {
	var (
		cfg *rest.Config
		err error
	)
	if o.InCluster {
		cfg, err = rest.InClusterConfig()
	} else {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		if o.Kubeconfig != "" {
			rules.ExplicitPath = o.Kubeconfig
		}
		overrides := &clientcmd.ConfigOverrides{CurrentContext: o.Context}
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("loading kubernetes client config: %w", err)
	}
	cfg.UserAgent = o.UserAgent
	// The tool only issues a handful of list calls per namespace.
	cfg.QPS = 20
	cfg.Burst = 40
	return kubernetes.NewForConfig(cfg)
}
