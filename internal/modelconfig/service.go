// Package modelconfig reads and writes the kagent ModelConfigs of a place:
// the installation's own namespace, or an Agent Platform organization's
// namespace or public namespace. A place is named by an owner, never by a
// namespace: no organization is the installation's models, organization is
// that organization's, and with public its public namespace. Every read and
// write is the caller's own; model-manager's identity only reads the
// Organization and its namespace to resolve the place.
package modelconfig

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/credential-api/client"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

// Owner names a place: the installation (no organization), an organization's
// namespace, or with Public its public namespace.
type Owner struct {
	Organization string
	Public       bool
}

// Validate refuses public without an organization.
func (o Owner) Validate() error {
	if o.Public && o.Organization == "" {
		return fmt.Errorf("%w: public names an organization's public namespace and needs organization", organization.ErrInvalid)
	}
	return nil
}

// Config is what the Service needs.
type Config struct {
	CredentialAPI *client.Client
	// Own are model-manager's own clients: they read the Organization and
	// its namespace, and nothing else.
	Own *toolkitk8s.Clients
	// Callers are the caller's clients for a request.
	Callers func(ctx context.Context) (*toolkitk8s.Clients, error)
	// InstallationNamespace holds the installation's models: model-manager's
	// kagent namespace.
	InstallationNamespace string
	// APIVersion is the kagent API group and version in use, followed as
	// discovery changes it.
	APIVersion func() string
}

// Service resolves places and acts on their ModelConfigs.
type Service struct {
	cfg       Config
	committer *gitops.Committer
}

// New builds the Service.
func New(cfg Config) (*Service, error) {
	if cfg.Own == nil || cfg.Callers == nil || cfg.APIVersion == nil || cfg.InstallationNamespace == "" {
		return nil, errors.New("modelconfig: own clients, caller clients, the kagent API version and the installation namespace are required")
	}
	return &Service{cfg: cfg}, nil
}

// WithCommitter enables ModelConfig changes through their owning Git source.
func (s *Service) WithCommitter(committer *gitops.Committer) {
	s.committer = committer
}

// resolver resolves organizations with the ModelConfig resource in use as
// the member resource, so a kagent group cut-over is followed.
func (s *Service) resolver() *organization.Resolver {
	return &organization.Resolver{
		Dynamic:            s.cfg.Own.Dynamic,
		Clientset:          s.cfg.Own.Clientset,
		MemberResource:     s.gvr().GroupResource(),
		ReservedNamespaces: []string{s.cfg.InstallationNamespace},
	}
}

// gvr is the ModelConfig resource of the kagent API version in use.
func (s *Service) gvr() schema.GroupVersionResource {
	gv, err := schema.ParseGroupVersion(s.cfg.APIVersion())
	if err != nil {
		gv = schema.GroupVersion{}
	}
	return gv.WithResource("modelconfigs")
}

// Place is a resolved owner: its namespace and the caller's clients.
type Place struct {
	Owner     Owner
	Namespace string
	caller    *toolkitk8s.Clients
}

var errCallerUnauthorized = errors.New("caller access review unauthorized")

// Place resolves o for the caller of ctx.
func (s *Service) Place(ctx context.Context, o Owner) (*Place, error) {
	if err := o.Validate(); err != nil {
		return nil, kind(err)
	}
	caller, err := s.cfg.Callers(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", backend.ErrUnavailable, err)
	}
	if o.Organization == "" {
		return &Place{Owner: o, Namespace: s.cfg.InstallationNamespace, caller: caller}, nil
	}
	callerAuthorizer := caller.Authorizer()
	review := authorizer.AuthorizerFunc(func(ctx context.Context, attributes authorizer.Attributes) (authorizer.Decision, string, error) {
		decision, reason, err := callerAuthorizer.Authorize(ctx, attributes)
		if apierrors.IsUnauthorized(err) {
			err = fmt.Errorf("%w: %w", errCallerUnauthorized, err)
		}
		return decision, reason, err
	})
	ns, err := s.resolver().Resolve(ctx, review, o.Organization, o.Public)
	if err != nil {
		if errors.Is(err, errCallerUnauthorized) {
			return nil, err
		}
		return nil, kind(err)
	}
	return &Place{Owner: o, Namespace: ns.Name, caller: caller}, nil
}

// kind wraps a resolver error with model-manager's error kind of the same
// meaning, keeping its text.
func kind(err error) error {
	switch {
	case errors.Is(err, organization.ErrInvalid):
		return fmt.Errorf("%w: %w", backend.ErrInvalid, err)
	case errors.Is(err, organization.ErrNotFound):
		return fmt.Errorf("%w: %w", backend.ErrNotFound, err)
	case errors.Is(err, organization.ErrConflict):
		return fmt.Errorf("%w: %w", backend.ErrConflict, err)
	default:
		return fmt.Errorf("%w: %v", backend.ErrUnavailable, err)
	}
}
