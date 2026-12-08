package gitops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	fluxtarget "github.com/giantswarm/gitops-commit/target/flux"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/model-manager/internal/backend"
)

// Applying is the Flux object that applies obj now, nil when none does. The
// labels name it (OwnerOf). A Kustomization's labels count only when it lists
// obj in its inventory (status.inventory, what it applied last; gitops-commit's
// flux.Resolver): labels it does not list are applied by nothing, and nothing
// reverts a live change. They are forged, or left behind: the object's file
// was removed from git while the Kustomization does not prune (spec.prune
// false), which leaves the object on the cluster with its labels. So is obj
// when the Kustomization is gone: nothing applies it again. Labels an
// existing Kustomization cannot confirm still stand, and the owner says why
// (Unconfirmed): it has recorded no inventory yet, or obj's inventory id is
// ambiguous, and Flux may still apply obj. A HelmRelease renders obj for as
// long as the labels say. dyn reads the Kustomization on the cluster obj
// lives on.
func Applying(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (*Owner, error) {
	r, err := owning(ctx, localReader(dyn), obj)
	return r.owner, err
}

// ApplyingOn is Applying for obj on cluster, a remote cluster that Flux on
// model-manager's own cluster applies to through cluster's kubeconfig
// Secret; nil is model-manager's own cluster (Applying). flux returns the
// caller's client of model-manager's own cluster. On a remote cluster two
// Flux installations may apply obj, and an owner either one confirms counts:
//
//   - Flux on model-manager's own cluster, read with mode commit's reader
//     (readerOn): a Kustomization's labels count only when it applies through
//     the cluster's Secret and lists obj, so a live write and a commit hold
//     them to the same Kustomization. Where model-manager cannot name the
//     Secret (the target names no organization) it holds the labels to no
//     inventory there: the owner they name is Unconfirmed, as Flux may still
//     apply obj.
//   - Flux on the remote cluster itself, read with the cluster's client
//     (gitops-commit's flux.NewResolver, as Applying reads model-manager's
//     own): a Kustomization there that lists obj.
//
// A confirmed owner wins over an Unconfirmed one, and an owner either one
// finds wins over the other's failed read; a read that failed is the answer
// only where neither finds an owner. The owner carries its Source where its
// Kustomization builds from a source that is not git, read on the cluster
// that confirmed it (owning), so RefuseSourced reads nothing. A
// HelmRelease's labels, and none, read as in Applying.
func ApplyingOn(ctx context.Context, flux func(context.Context) (dynamic.Interface, error), cluster *Cluster, obj *unstructured.Unstructured) (*Owner, error) {
	owner, _, err := applyingOn(ctx, flux, cluster, obj, owning)
	return owner, err
}

// applyingOn is ApplyingOn, asking each Flux with ask (owning, or resolve
// for the commit target), and, where the owner is the one Flux on the remote
// cluster itself finds (onCluster), that Flux's answer for obj, nil
// otherwise: the commit target it follows, which mode commit's reader does not
// find, as it holds Kustomizations to the cluster's kubeconfig Secret.
func applyingOn(ctx context.Context, flux func(context.Context) (dynamic.Interface, error), cluster *Cluster, obj *unstructured.Unstructured, ask asker) (*Owner, *resolved, error) {
	owner := OwnerOf(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization {
		return owner, nil, nil
	}
	var through *Owner
	r, err := readerOn(ctx, flux, cluster)
	switch {
	case errors.Is(err, errNoKubeConfig):
		through, err = unconfirmedWithoutSecret(owner, cluster, obj), nil
	case err == nil:
		var res resolved
		res, err = ask(ctx, r, obj)
		through = res.owner
	}
	if cluster == nil || confirmed(through) {
		return through, nil, err
	}
	on, onErr := onCluster(ctx, cluster, obj, ask)
	switch {
	case confirmed(on.owner):
		return on.owner, &on, nil
	case through != nil:
		return through, nil, nil
	case on.owner != nil:
		return on.owner, &on, nil
	}
	return nil, nil, cmp.Or(err, onErr)
}

// onCluster is the answer of Flux on cluster itself for obj, asked with ask
// and read with cluster's client (gitops-commit's flux.NewResolver).
func onCluster(ctx context.Context, cluster *Cluster, obj *unstructured.Unstructured, ask asker) (resolved, error) {
	objects, err := cluster.Dynamic(ctx)
	if err != nil {
		return resolved{}, err
	}
	return ask(ctx, localReader(objects), obj)
}

// asker is owning or resolve: a reader's answer for an object.
type asker func(context.Context, reader, *unstructured.Unstructured) (resolved, error)

// confirmed reports whether owner is an owner whose Kustomization lists the
// object, or a HelmRelease: one with no Unconfirmed.
func confirmed(owner *Owner) bool {
	return owner != nil && owner.Unconfirmed == ""
}

// unconfirmedWithoutSecret is owner, the Kustomization obj's labels name on
// cluster, whose kubeconfig Secret model-manager cannot name: Unconfirmed,
// naming the labels and the cause. Labels without the Kustomization's
// namespace name none, as for the resolver.
func unconfirmedWithoutSecret(owner *Owner, cluster *Cluster, obj *unstructured.Unstructured) *Owner {
	if owner.Namespace == "" {
		return nil
	}
	owner.Unconfirmed = fmt.Sprintf("the labels of %s name %s, and %s", describe(obj.GetKind(), obj.GetNamespace(), obj.GetName()), owner, noKubeConfig(cluster))
	return owner
}

// errNoKubeConfig is readerOn's answer for a remote cluster whose kubeconfig
// Secret model-manager cannot name.
var errNoKubeConfig = errors.New("no kubeconfig Secret")

// readerOn is the Flux provenance reader of cluster, where a part lands or
// an object lives (nil: model-manager's own): flux returns the caller's
// client of model-manager's own cluster, where Flux runs; on a remote
// cluster the reader reads the objects with cluster's client and holds the
// Kustomizations to its kubeconfig Secret (remoteReader). errNoKubeConfig
// when model-manager cannot name that Secret.
func readerOn(ctx context.Context, flux func(context.Context) (dynamic.Interface, error), cluster *Cluster) (reader, error) {
	if cluster != nil && cluster.KubeConfig == nil {
		return reader{}, errNoKubeConfig
	}
	dyn, err := flux(ctx)
	if err != nil {
		return reader{}, err
	}
	if cluster == nil {
		return localReader(dyn), nil
	}
	objects, err := cluster.Dynamic(ctx)
	if err != nil {
		return reader{}, err
	}
	return remoteReader(dyn, objects, *cluster.KubeConfig), nil
}

// reader reads the Flux provenance of the objects on one cluster: flux is
// the caller's client of the cluster Flux runs on (model-manager's own),
// which reads the Kustomizations, GitRepositories and HelmReleases; objects
// the caller's client of the objects' cluster, which reads their Namespace;
// resolver gitops-commit's Flux resolver for that cluster. kubeConfig is the
// Secret through which Flux applies to a remote cluster, nil for
// model-manager's own.
type reader struct {
	flux, objects dynamic.Interface
	resolver      *fluxtarget.Resolver
	kubeConfig    *types.NamespacedName
}

// localReader reads the objects on the cluster dyn reaches, where Flux runs.
func localReader(dyn dynamic.Interface) reader {
	return reader{flux: dyn, objects: dyn, resolver: fluxtarget.NewResolver(dyn)}
}

// remoteReader reads the objects on the cluster objects reaches, to which
// Flux, on the cluster flux reaches, applies through the Secret kubeConfig.
func remoteReader(flux, objects dynamic.Interface, kubeConfig types.NamespacedName) reader {
	return reader{flux: flux, objects: objects, resolver: fluxtarget.NewRemoteResolver(flux, objects, kubeConfig), kubeConfig: &kubeConfig}
}

// appliesHere reports whether the Flux object obj, a Kustomization or a
// HelmRelease, applies to the reader's cluster: to model-manager's own when
// it has no spec.kubeConfig; to a remote one when it lives in the Secret's
// namespace and its spec.kubeConfig.secretRef names the Secret, with no
// configMapRef. These are the resolver's rules.
func (r reader) appliesHere(obj *unstructured.Unstructured) bool {
	kubeConfig, _, _ := unstructured.NestedMap(obj.Object, "spec", "kubeConfig")
	if r.kubeConfig == nil {
		return len(kubeConfig) == 0
	}
	secret, _, _ := unstructured.NestedString(kubeConfig, "secretRef", "name")
	configMap, _, _ := unstructured.NestedString(kubeConfig, "configMapRef", "name")
	return obj.GetNamespace() == r.kubeConfig.Namespace && secret == r.kubeConfig.Name && configMap == ""
}

// resolved is the Flux resolver's answer for an object: its owner, as
// Applying reports it, and, for a Kustomization that lists the object, the
// commit target.
type resolved struct {
	owner  *Owner
	target target.Target
	// noTarget is why owner gives no commit target: its labels are
	// unconfirmed, or the Kustomization's source is no GitHub branch or could
	// not be read. nil with a target, and for an object owner is nil for.
	noTarget error
	// notApplied is the resolver's answer for Kustomization labels that do
	// not count (owner nil): why the Kustomization does not apply the object.
	notApplied error
}

// owning asks r's Flux resolver which Kustomization applies obj, the one
// its labels name (flux.Resolver.ControllerOf). It stops before the
// Kustomization's source: a source that gives no commit target, or whose read
// fails, leaves a confirmed owner confirmed. The owner carries its Source,
// read from the Kustomization that confirmed it, where that builds from a
// source that is not git. An error is a read of the Kustomization that failed.
func owning(ctx context.Context, r reader, obj *unstructured.Unstructured) (resolved, error) {
	owner := OwnerOf(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization {
		return resolved{owner: owner}, nil
	}
	c, err := r.resolver.ControllerOf(ctx, obj)
	switch {
	case err == nil:
		return resolved{owner: withSource(owner, c)}, nil
	case errors.Is(err, target.ErrControllerNotFound):
		// Labels left over by a Kustomization that is gone: nothing applies
		// the object again.
		return resolved{notApplied: err}, nil
	case errors.Is(err, target.ErrUnconfirmed):
		owner.Unconfirmed = strings.TrimPrefix(err.Error(), target.ErrUnconfirmed.Error()+": ")
		return resolved{owner: owner, noTarget: err}, nil
	case errors.Is(err, target.ErrNotApplied):
		return resolved{notApplied: err}, nil
	case errors.Is(err, fluxtarget.ErrUnknownObject):
		// The inventory lists obj; the Kustomization does not decode.
		return resolved{owner: owner, noTarget: err}, nil
	case refused(err, KustomizationGVR):
		return resolved{}, fmt.Errorf("%w: you may not read %s, which the labels of %s %s/%s name: model-manager cannot confirm whether Flux applies the object", backend.ErrForbidden, owner, obj.GetKind(), obj.GetNamespace(), obj.GetName())
	default:
		return resolved{}, fmt.Errorf("read the Flux provenance of %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
}

// withSource is owner, confirmed by the Kustomization c, with its Source
// where c builds from a source that is not a GitRepository.
func withSource(owner *Owner, c target.Controller) *Owner {
	k, err := fluxtarget.KustomizationOf(c)
	if err != nil || k.SourceRef.Kind == "" || k.SourceRef.Name == "" || k.SourceRef.Kind == fluxtarget.KindGitRepository {
		return owner
	}
	owner.Source = k.SourceRef.Kind + " " + cmp.Or(k.SourceRef.Namespace, k.Namespace) + "/" + k.SourceRef.Name
	return owner
}

// resolve is owning with the commit target of a confirmed Kustomization
// owner: where obj's file lives (flux.Resolver.ForObject). A source that
// gives no commit target is the owner's noTarget; any other failed read is
// the error.
func resolve(ctx context.Context, r reader, obj *unstructured.Unstructured) (resolved, error) {
	res, err := owning(ctx, r, obj)
	if err != nil || res.owner == nil || res.owner.Kind != KindKustomization || res.noTarget != nil {
		return res, err
	}
	t, err := r.resolver.ForObject(ctx, obj)
	switch {
	case err == nil:
		res.target = t
	case sourceError(err):
		res.noTarget = err
	case refused(err, GitRepositoryGVR):
		// The inventory lists obj; the caller may not read where its file lives.
		res.noTarget = fmt.Errorf("%w: you may not read the GitRepository that %s builds from", backend.ErrForbidden, res.owner)
	default:
		return resolved{}, fmt.Errorf("read the Flux provenance of %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	return res, nil
}

// sourceErrors are the Flux resolver's answers (gitops-commit's flux and
// provenance) for a Kustomization whose source gives no commit target: its
// GitRepository is gone, it is not a GitRepository, it follows no branch, it
// is not on GitHub, or the path leaves the repository.
var sourceErrors = []error{fluxtarget.ErrNotFound, fluxtarget.ErrNotGit, provenance.ErrNoBranch, provenance.ErrNotGitHub, provenance.ErrInvalidPath, fluxtarget.ErrUnknownObject}

// sourceError reports whether err is the resolver's answer that a
// Kustomization's source gives no commit target. The resolver answers it
// only after the inventory listed the object.
func sourceError(err error) bool {
	return slices.ContainsFunc(sourceErrors, func(sentinel error) bool { return errors.Is(err, sentinel) })
}

// refused reports whether err is the API server refusing the caller's read
// of a gvr object. The answer itself stays out of model-manager's messages,
// which the API layer shows: the caller sees what model-manager could not
// read, not the server's text.
func refused(err error, gvr schema.GroupVersionResource) bool {
	var status apierrors.APIStatus
	if !apierrors.IsForbidden(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Group == gvr.Group && details.Kind == gvr.Resource
}

// kept is the Kustomization that left obj behind on r's cluster: its labels
// name it, it applies to that cluster, its inventory does not list obj, and
// it does not prune obj (spec.prune false, or obj's own
// kustomize.toolkit.fluxcd.io/prune: disabled): r's resolver answers
// target.ErrNotPruned. The file was removed from git, and Flux will not delete
// obj: only a live removal takes it away. nil for any other object: one git
// still declares, and one whose labels name a Kustomization that applies to
// another cluster, which never applied it.
func kept(ctx context.Context, r reader, obj *unstructured.Unstructured) (*Owner, error) {
	owner := OwnerOf(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization || owner.Namespace == "" {
		return nil, nil
	}
	res, err := owning(ctx, r, obj)
	if err != nil || !errors.Is(res.notApplied, target.ErrNotPruned) {
		return nil, err
	}
	return owner, nil
}

// Refuse is ErrGitOpsOwned for an object Flux applies from git, or may still
// apply (Applying, RefuseSourced), nil for one written live or left behind by
// its Kustomization.
func Refuse(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) error {
	owner, err := Applying(ctx, dyn, obj)
	if err != nil {
		return err
	}
	return RefuseSourced(obj.GetKind(), obj.GetNamespace(), obj.GetName(), owner)
}
