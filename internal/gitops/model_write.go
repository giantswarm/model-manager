package gitops

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/backend"
)

func (c *Committer) planModelWrite(ctx context.Context, remote Remote, loc location, part Part, base string, write *ModelWrite) (Part, error) {
	if len(part.Write) != 1+len(write.Others) || len(part.Remove) != 0 {
		return Part{}, fmt.Errorf("a model write needs a manifest for every affected ModelConfig")
	}
	part.Write = slices.Clone(part.Write)
	for i, desired := range part.Write {
		if desired.GetKind() != "ModelConfig" {
			return Part{}, fmt.Errorf("a model write can only change ModelConfigs")
		}
		source, err := c.readModelWrite(ctx, remote, loc, base, desired, write)
		if err != nil {
			return Part{}, err
		}
		part.Write[i] = source
	}
	return part, nil
}

func (c *Committer) readModelWrite(ctx context.Context, remote Remote, loc location, base string, desired *unstructured.Unstructured, write *ModelWrite) (*unstructured.Unstructured, error) {
	name := fileOf(loc.directory(), desired)
	raw, err := remote.ReadFile(ctx, loc.Repository, base, name)
	if err != nil && !errors.Is(err, forge.ErrFileNotFound) {
		return nil, c.commitError(err)
	}
	if write.Transform == nil {
		if raw != nil {
			return nil, fmt.Errorf("%w: %s already exists in %s", backend.ErrConflict, name, loc.Repository)
		}
		return desired, nil
	}
	if raw == nil {
		return nil, fmt.Errorf("%w: ModelConfig %s/%s is not declared at %s in %s. Update its owning file", backend.ErrGitOpsOwned, desired.GetNamespace(), desired.GetName(), name, loc.Repository)
	}
	if err := layout.CheckObjectFile(raw, desired); err != nil {
		return nil, fmt.Errorf("%w: cannot edit %s: %v", backend.ErrConflict, name, err)
	}
	source := &unstructured.Unstructured{}
	if err := sigsyaml.Unmarshal(raw, &source.Object); err != nil {
		return nil, fmt.Errorf("%w: cannot read the model manifest at %s", backend.ErrInvalid, name)
	}
	if err := write.Transform(source); err != nil {
		return nil, err
	}
	return source, nil
}
