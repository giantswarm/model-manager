// Package kube builds the Kubernetes clients model-manager uses for agent
// wiring and the kserve driver: in-cluster when running as a pod, kubeconfig
// (+ context) otherwise. With downstream OAuth on, a request that carries the
// caller's ID token gets clients that present that token instead — the
// caller's RBAC governs request-scoped operations. Backend discovery and
// local gateway reconciliation use the ServiceAccount.
package kube

import (
	"context"
	"fmt"
	"os"

	"k8s.io/client-go/rest"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/model-manager/internal/idtoken"
)

// Factory selects explicitly configured application clients or caller clients.
type Factory struct {
	*toolkitk8s.Clients
	users *toolkitk8s.UserClients
}

// Config selects how to reach the API server.
type Config struct {
	// Kubeconfig is an explicit kubeconfig path; empty uses the default
	// loading rules ($KUBECONFIG, ~/.kube/config).
	Kubeconfig string
	// Context overrides the kubeconfig's current context.
	Context string
	// InCluster forces in-cluster auth. When false and no kubeconfig is
	// found, in-cluster auth is still tried if the pod environment is present.
	InCluster bool
}

// New builds the clients.
func New(cfg Config) (*Factory, error) {
	restCfg, err := restConfig(cfg)
	if err != nil {
		return nil, err
	}
	restCfg.UserAgent = "model-manager"
	return fromRESTConfig(restCfg)
}

func fromRESTConfig(restCfg *rest.Config) (*Factory, error) {
	restCfg = rest.CopyConfig(restCfg)
	if restCfg.QPS == 0 {
		restCfg.QPS = 100
	}
	if restCfg.Burst == 0 {
		restCfg.Burst = 200
	}
	clients, err := toolkitk8s.NewClients(restCfg)
	if err != nil {
		return nil, err
	}
	users, err := toolkitk8s.NewUserClients(restCfg, restCfg.WrapTransport)
	if err != nil {
		return nil, err
	}
	return &Factory{Clients: clients, users: users}, nil
}

// For selects caller clients when a token is present, including after expiry.
// Calls without a token use the explicitly configured base clients.
func (c *Factory) For(ctx context.Context) (*toolkitk8s.Clients, error) {
	token, ok := idtoken.FromContext(ctx)
	if !ok {
		return c.Clients, nil
	}
	clients, err := c.users.ForToken(token)
	if err != nil {
		return nil, fmt.Errorf("caller-token Kubernetes clients: %w", err)
	}
	return clients, nil
}

func restConfig(cfg Config) (*rest.Config, error) {
	options := toolkitk8s.RESTConfigOptions{
		KubeconfigPath: cfg.Kubeconfig,
		ContextName:    cfg.Context,
		InCluster:      cfg.InCluster,
	}
	config, err := toolkitk8s.LoadRESTConfig(options)
	if err != nil && !cfg.InCluster && (cfg.Kubeconfig != "" || cfg.Context != "") && os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		if inCluster, fallbackErr := toolkitk8s.LoadRESTConfig(toolkitk8s.RESTConfigOptions{InCluster: true}); fallbackErr == nil {
			return inCluster, nil
		}
	}
	return config, err
}
