// Package gitops tells an object Flux applies from git from one written
// live. An object carrying a HelmRelease's provenance labels (an object a
// chart Flux installs renders) is GitOps-owned whatever its
// app.kubernetes.io/managed-by says. A Kustomization's labels count only when
// that Kustomization lists the object in its inventory (gitops-commit's
// target.Flux): whoever may write an object may set its labels. A manifest
// committed by model-manager carries model-manager's own labels, so the
// inventory still recognises it as the model's wiring, and the provenance is
// what makes it read-only live. A write changes such an object in git (mode
// commit) or not at all; a live change would be reverted on Flux's next
// reconciliation.
package gitops

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/provenance"
	fluxtarget "github.com/giantswarm/gitops-commit/target"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/model-manager/internal/backend"
)

// The labels Flux sets on every object it applies.
const (
	LabelKustomizeName      = fluxtarget.LabelKustomizeName
	LabelKustomizeNamespace = fluxtarget.LabelKustomizeNamespace
	LabelHelmName           = "helm.toolkit.fluxcd.io/name"
	LabelHelmNamespace      = "helm.toolkit.fluxcd.io/namespace"
)

// The kinds of Flux object that apply an object.
const (
	KindKustomization = "Kustomization"
	KindHelmRelease   = "HelmRelease"
)

// Owner is the Flux object that applies an object from git; the backend
// package declares it so a served model reports its owner (LoadedModel).
type Owner = backend.GitOpsOwner

// OwnerOf is the Flux object the labels name, nil for an object Flux does not
// apply. A Kustomization's labels win over a HelmRelease's: the Kustomization
// is where the file lives. It reads labels only: Applying holds a
// Kustomization to its inventory.
func OwnerOf(labels map[string]string) *Owner {
	if name := labels[LabelKustomizeName]; name != "" {
		return &Owner{Kind: KindKustomization, Namespace: labels[LabelKustomizeNamespace], Name: name}
	}
	if name := labels[LabelHelmName]; name != "" {
		return &Owner{Kind: KindHelmRelease, Namespace: labels[LabelHelmNamespace], Name: name}
	}
	return nil
}

// Refusal is the error text of a live write on an object Flux applies: what
// it is, who applies it, and the way out. Labels the Kustomization cannot
// confirm name the cause.
func Refusal(kind, namespace, name string, owner *Owner) string {
	switch {
	case owner.Kind == KindHelmRelease:
		return fmt.Sprintf("%s %s/%s is rendered by %s: a live change would be reverted by Flux; change the release's values in git", kind, namespace, name, owner)
	case owner.Unconfirmed != "":
		return fmt.Sprintf("%s: model-manager cannot confirm the labels, and Flux may still apply %s %s/%s and revert a live change; use mode commit, and name repository, branch and path where it finds no target", owner.Unconfirmed, kind, namespace, name)
	}
	return fmt.Sprintf("%s %s/%s is applied from git by %s: a live change would be reverted by Flux; use mode commit to change it in its repository", kind, namespace, name, owner)
}

// RefuseOwned is ErrGitOpsOwned for kind namespace/name, an object owner
// applies, or may still apply (Applying), nil for a nil owner: Refusal's
// text, except for an object that its Kustomization applies from a source
// that is not git, which names that source (nonGitSource) — mode commit
// refuses it too. dyn reads the Kustomization again, on the cluster Applying
// read it on: the refusal makes that read, Applying and the views do not.
func RefuseOwned(ctx context.Context, dyn dynamic.Interface, kind, namespace, name string, owner *Owner) error {
	if owner == nil {
		return nil
	}
	if source, ok := nonGitSource(ctx, dyn, describe(kind, namespace, name), owner); ok {
		return fmt.Errorf("%w: %s: a live write would be undone on the next reconciliation. Change it in that source", backend.ErrGitOpsOwned, source)
	}
	return fmt.Errorf("%w: %s", backend.ErrGitOpsOwned, Refusal(kind, namespace, name, owner))
}

// sourceRefusal refuses a write in mode commit of what, an object the
// Kustomization owner lists, where err, the resolver's answer, says that
// its source gives no commit target (sourceError). A target the caller names
// does not take its place: Flux applies what from that source. A source that
// is not git is named (nonGitSource).
func sourceRefusal(ctx context.Context, dyn dynamic.Interface, what string, owner *Owner, err error) error {
	if errors.Is(err, provenance.ErrNotGit) {
		if source, ok := nonGitSource(ctx, dyn, what, owner); ok {
			return fmt.Errorf("%w: %s: Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", backend.ErrInvalid, source)
		}
	}
	return fmt.Errorf("%w: no commit target: %v", backend.ErrInvalid, err)
}

// nonGitSource says where Flux applies what from, an object the
// Kustomization owner lists, when that Kustomization builds from a source
// that is no GitRepository, such as an OCIRepository or a Bucket: the
// Kustomization and the source's kind, namespace and name, which dyn reads
// again. ok is false for another owner (a HelmRelease, labels the
// Kustomization cannot confirm), for a git source, and where the
// Kustomization cannot be read again or names no source.
func nonGitSource(ctx context.Context, dyn dynamic.Interface, what string, owner *Owner) (string, bool) {
	if owner == nil || owner.Kind != KindKustomization || owner.Unconfirmed != "" {
		return "", false
	}
	ks, err := dyn.Resource(KustomizationGVR).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if err != nil {
		return "", false
	}
	kind, name := nested(ks, "spec", "sourceRef", "kind"), nested(ks, "spec", "sourceRef", "name")
	if kind == "" || name == "" || kind == provenance.KindGitRepository {
		return "", false
	}
	namespace := cmp.Or(nested(ks, "spec", "sourceRef", "namespace"), owner.Namespace)
	return fmt.Sprintf("%s is applied by the Flux Kustomization %s/%s from the %s %s/%s, which is not a git source", what, owner.Namespace, owner.Name, kind, namespace, name), true
}

// describe names an object in a message: "Kind namespace/name", or "Kind
// name" for a cluster-scoped one.
func describe(kind, namespace, name string) string {
	if namespace == "" {
		return kind + " " + name
	}
	return kind + " " + namespace + "/" + name
}
