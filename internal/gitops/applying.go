package gitops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/provenance"
	fluxtarget "github.com/giantswarm/gitops-commit/target"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/model-manager/internal/backend"
)

// Applying is the Flux object that applies obj now, nil when none does. The
// labels name it (OwnerOf). A Kustomization's labels count only when it lists
// obj in its inventory (status.inventory, what it applied last; gitops-commit's
// target.Flux): labels it does not list are applied by nothing, and nothing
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
	r, err := resolve(ctx, dyn, obj)
	return r.owner, err
}

// resolved is the Flux resolver's answer for an object: its owner, as
// Applying reports it, and, for a Kustomization that lists the object, the
// commit target.
type resolved struct {
	owner  *Owner
	target fluxtarget.Target
	// noTarget is why owner gives no commit target: its labels are
	// unconfirmed, or the Kustomization's source is no GitHub branch or could
	// not be read. nil with a target, and for an object owner is nil for.
	noTarget error
	// notApplied is the resolver's answer for Kustomization labels that do
	// not count (owner nil): why the Kustomization does not apply the object.
	notApplied error
}

// resolve asks gitops-commit's Flux resolver, reading with dyn, about obj's
// Kustomization labels. An error is a read of the Kustomization that failed.
func resolve(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (resolved, error) {
	owner := OwnerOf(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization {
		return resolved{owner: owner}, nil
	}
	t, err := fluxtarget.NewFlux(dyn).ForObject(ctx, obj)
	switch {
	case err == nil:
		return resolved{owner: owner, target: t}, nil
	case errors.Is(err, fluxtarget.ErrUnconfirmed):
		gone, readErr := kustomizationGone(ctx, dyn, owner)
		if readErr != nil {
			return resolved{}, fmt.Errorf("read the Flux provenance of %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), readErr)
		}
		if gone {
			return resolved{notApplied: err}, nil
		}
		owner.Unconfirmed = strings.TrimPrefix(err.Error(), fluxtarget.ErrUnconfirmed.Error()+": ")
		return resolved{owner: owner, noTarget: err}, nil
	case errors.Is(err, fluxtarget.ErrNotApplied):
		return resolved{notApplied: err}, nil
	case sourceError(err):
		// The inventory lists obj; its source gives no commit target.
		return resolved{owner: owner, noTarget: err}, nil
	case refused(err, GitRepositoryGVR):
		// The inventory lists obj; the caller may not read where its file lives.
		return resolved{owner: owner, noTarget: fmt.Errorf("%w: you may not read the GitRepository that %s builds from", backend.ErrForbidden, owner)}, nil
	case refused(err, KustomizationGVR):
		return resolved{}, fmt.Errorf("%w: you may not read %s, which the labels of %s %s/%s name: model-manager cannot confirm whether Flux applies the object", backend.ErrForbidden, owner, obj.GetKind(), obj.GetNamespace(), obj.GetName())
	default:
		return resolved{}, fmt.Errorf("read the Flux provenance of %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
}

// kustomizationGone tells the resolver's ErrUnconfirmed for a Kustomization
// that does not exist, whose labels are left over and name nothing that
// applies the object again, from the one for a Kustomization that exists and
// cannot confirm them yet: it reads the Kustomization owner.
func kustomizationGone(ctx context.Context, dyn dynamic.Interface, owner *Owner) (bool, error) {
	_, err := dyn.Resource(KustomizationGVR).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get %s: %w", owner, err)
	}
	return false, nil
}

// sourceErrors are provenance's answers for a Kustomization whose source
// gives no commit target: its GitRepository is gone, it is not a
// GitRepository, it follows no branch, it is not on GitHub, or the path
// leaves the repository.
var sourceErrors = []error{provenance.ErrNotFound, provenance.ErrNotGit, provenance.ErrNoBranch, provenance.ErrNotGitHub, provenance.ErrInvalidPath, provenance.ErrUnknownObject}

// sourceError reports whether err is provenance's answer that a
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

// Kept is the Kustomization that left obj behind: its labels name it, its
// inventory does not list obj (Applying answers nil), and it does not prune
// (spec.prune false), which Kept reads. The file was removed from git, and
// Flux will not delete obj: only a live removal takes it away. nil for any
// other object, one git still declares included. The resolver does not
// confirm an object through a Kustomization that applies to another cluster
// (spec.kubeConfig), so Kept reads that inventory itself, as the remote
// commit path follows the labels. dyn reads the Kustomization, on the
// cluster Flux runs on.
func Kept(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (*Owner, error) {
	owner := OwnerOf(obj.GetLabels())
	if owner == nil || owner.Kind != KindKustomization || owner.Namespace == "" {
		return nil, nil
	}
	r, err := resolve(ctx, dyn, obj)
	if err != nil || r.owner != nil {
		return nil, err
	}
	ks, err := dyn.Resource(KustomizationGVR).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s for whether it prunes %s %s/%s: %w", owner, obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
	}
	if prune, _, _ := unstructured.NestedBool(ks.Object, "spec", "prune"); prune {
		return nil, nil
	}
	if kubeConfigSecret(ks) != "" && !dropped(ks, obj) {
		return nil, nil
	}
	return owner, nil
}

// dropped reports whether the Kustomization ks has recorded an inventory that
// does not list obj: an entry's id is kustomize-controller's
// namespace_name_group_kind, the group empty for the core API.
func dropped(ks, obj *unstructured.Unstructured) bool {
	entries, recorded, _ := unstructured.NestedSlice(ks.Object, "status", "inventory", "entries")
	gvk := obj.GroupVersionKind()
	id := strings.Join([]string{obj.GetNamespace(), obj.GetName(), gvk.Group, gvk.Kind}, "_")
	return recorded && !slices.ContainsFunc(entries, func(e any) bool {
		entry, _ := e.(map[string]any)
		return entry["id"] == id
	})
}

// Refuse is ErrGitOpsOwned for an object Flux applies from git, or may still
// apply (Applying), nil for one written live or left behind by its
// Kustomization.
func Refuse(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) error {
	owner, err := Applying(ctx, dyn, obj)
	if err != nil {
		return err
	}
	if owner == nil {
		return nil
	}
	return fmt.Errorf("%w: %s", backend.ErrGitOpsOwned, Refusal(obj.GetKind(), obj.GetNamespace(), obj.GetName(), owner))
}
