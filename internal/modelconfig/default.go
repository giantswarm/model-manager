package modelconfig

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

type DefaultModelResult struct {
	Name      string         `json:"name"`
	Namespace string         `json:"namespace"`
	Mode      string         `json:"mode"`
	DryRun    bool           `json:"dryRun"`
	Commit    *gitops.Result `json:"commit,omitempty"`
}

// SetDefaultModel moves the default mark to the ModelConfig name. A nonempty
// etag that is not that ModelConfig's (ETag) refuses the move as a conflict;
// the ModelConfigs that lose the mark are written at the version listed.
func (s *Service) SetDefaultModel(ctx context.Context, place *Place, name, etag string, options ModelWriteOptions) (*DefaultModelResult, error) {
	mode, err := modelWriteMode(options.Mode)
	if err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, fmt.Errorf("%w: invalid model name", backend.ErrInvalid)
	}
	resource := place.caller.Dynamic.Resource(s.gvr()).Namespace(place.Namespace)
	list, err := resource.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, kubeError(err, "list ModelConfigs in "+place.Namespace)
	}
	var target *unstructured.Unstructured
	var previous []*unstructured.Unstructured
	for i := range list.Items {
		object := &list.Items[i]
		switch {
		case object.GetName() == name:
			target = object
		case object.GetAnnotations()[DefaultAnnotation] == "true":
			previous = append(previous, object)
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%w: ModelConfig %s/%s", backend.ErrNotFound, place.Namespace, name)
	}
	if err := s.checkETag(place, target, etag); err != nil {
		return nil, err
	}
	result := &DefaultModelResult{Name: name, Namespace: place.Namespace, Mode: mode, DryRun: options.DryRun}
	if len(previous) == 0 && target.GetAnnotations()[DefaultAnnotation] == "true" {
		return result, nil
	}

	models := append([]*unstructured.Unstructured{target}, previous...)
	write := make([]*unstructured.Unstructured, 0, len(models))
	for _, object := range models {
		if modelManagedBy(object) == "Helm" {
			return nil, fmt.Errorf("%w: ModelConfig %s/%s is managed by Helm. Change its owning Helm values", backend.ErrGitOpsOwned, place.Namespace, object.GetName())
		}
		desired := object.DeepCopy()
		markDefault(desired, name)
		write = append(write, desired)
	}
	if mode == modelModeCommit {
		if s.committer == nil {
			return nil, fmt.Errorf("%w: GitOps commit mode is not configured", backend.ErrUnsupported)
		}
		result.Commit, err = s.committer.Commit(ctx, gitops.Request{
			Namespace: place.Namespace, Existing: target, Write: write, DryRun: options.DryRun, Target: options.target(),
			Verb: "set-default", Subject: name, Tool: "set_default_model",
			Summary: fmt.Sprintf("Selects ModelConfig %s/%s as the default", place.Namespace, name),
			ModelWrite: &gitops.ModelWrite{Others: previous, Transform: func(object *unstructured.Unstructured) error {
				if object.GetName() != name && object.GetAnnotations()[DefaultAnnotation] != "true" {
					return fmt.Errorf("%w: the default mark on ModelConfig %s/%s is applied outside its manifest. Change its GitOps source", backend.ErrGitOpsOwned, place.Namespace, object.GetName())
				}
				markDefault(object, name)
				return nil
			}},
		})
		if err != nil {
			return nil, err
		}
		return result, nil
	}

	for _, object := range models {
		owner, err := gitops.Applying(ctx, place.caller.Dynamic, object)
		if err != nil {
			return nil, err
		}
		if err := gitops.RefuseSourced("ModelConfig", place.Namespace, object.GetName(), owner); err != nil {
			return nil, err
		}
	}
	check := metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict, DryRun: []string{metav1.DryRunAll}}
	for _, object := range write {
		if _, err := resource.Update(ctx, object, check); err != nil {
			return nil, kubeError(err, "check default annotation on ModelConfig "+place.Namespace+"/"+object.GetName())
		}
	}
	if options.DryRun {
		return result, nil
	}
	for i, object := range write {
		if _, err := resource.Update(ctx, object, metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict}); err != nil {
			failure := kubeError(err, "write default annotation on ModelConfig "+place.Namespace+"/"+object.GetName())
			if i > 0 {
				return nil, fmt.Errorf("%w. Retry selecting %s to clear the remaining default annotations", failure, name)
			}
			return nil, failure
		}
	}
	return result, nil
}

func markDefault(object *unstructured.Unstructured, name string) {
	annotations := object.GetAnnotations()
	if object.GetName() == name {
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[DefaultAnnotation] = "true"
	} else {
		delete(annotations, DefaultAnnotation)
	}
	object.SetAnnotations(annotations)
}
