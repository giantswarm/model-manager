package organizations

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

type ModelDeletion struct {
	Name      string         `json:"name"`
	Namespace string         `json:"namespace"`
	Deleted   bool           `json:"deleted"`
	DryRun    bool           `json:"dryRun"`
	Mode      string         `json:"mode"`
	Commit    *gitops.Result `json:"commit,omitempty"`
}

func (s *Service) DeleteModel(ctx context.Context, place *Place, name, mode string, dryRun bool) (*ModelDeletion, error) {
	if problems := validation.IsDNS1123Subdomain(name); len(problems) != 0 {
		return nil, fmt.Errorf("%w: invalid model name", backend.ErrInvalid)
	}
	mode, err := modelWriteMode(mode)
	if err != nil {
		return nil, err
	}

	resource := place.caller.Dynamic.Resource(s.gvr()).Namespace(place.Namespace)
	object, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, kubeError(err, "get ModelConfig "+place.Namespace+"/"+name)
	}
	if err := requireEditableModel(object); err != nil {
		return nil, err
	}

	result := &ModelDeletion{Name: name, Namespace: place.Namespace, Mode: mode, DryRun: dryRun}
	if mode == modelModeCommit {
		if s.committer == nil {
			return nil, fmt.Errorf("%w: GitOps commit mode is not configured", backend.ErrUnsupported)
		}
		result.Commit, err = s.committer.Commit(ctx, gitops.Request{
			Namespace: place.Namespace, Remove: []*unstructured.Unstructured{object}, Existing: object,
			Verb: "delete", Subject: name, Tool: "delete_model", DryRun: dryRun,
			Summary: fmt.Sprintf("Removes ModelConfig `%s/%s`.", place.Namespace, name), RequireMatchingRemoval: true,
		})
		if err != nil {
			return nil, err
		}
		return result, nil
	}

	owner, err := gitops.Applying(ctx, place.caller.Dynamic, object)
	if err != nil {
		return nil, err
	}
	if err := gitops.RefuseSourced("ModelConfig", place.Namespace, name, owner); err != nil {
		return nil, err
	}
	uid, version := object.GetUID(), object.GetResourceVersion()
	options := metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
	}
	if dryRun {
		options.DryRun = []string{metav1.DryRunAll}
	}
	if err := resource.Delete(ctx, name, options); err != nil {
		return nil, kubeError(err, "delete ModelConfig "+place.Namespace+"/"+name)
	}
	result.Deleted = !dryRun
	return result, nil
}
