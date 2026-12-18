package gitops

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/backend"
)

func (c *Committer) planModelWrite(ctx context.Context, remote Remote, loc location, part Part, base string, write *ModelWrite) (Part, error) {
	if len(part.Write) != 1 || part.Write[0].GetKind() != "ModelConfig" || len(part.Remove) != 0 {
		return Part{}, fmt.Errorf("a model write needs exactly one ModelConfig")
	}
	desired := part.Write[0]
	name := fileOf(loc.directory(), desired)
	raw, err := remote.ReadFile(ctx, loc.Repository, base, name)
	if err != nil && !errors.Is(err, forge.ErrFileNotFound) {
		return Part{}, c.commitError(err)
	}
	if write.Transform == nil {
		if raw != nil {
			return Part{}, fmt.Errorf("%w: %s already exists in %s", backend.ErrConflict, name, loc.Repository)
		}
		return part, nil
	}
	if raw == nil {
		return Part{}, fmt.Errorf("%w: ModelConfig %s/%s is not declared at %s in %s. Update its owning file", backend.ErrGitOpsOwned, desired.GetNamespace(), desired.GetName(), name, loc.Repository)
	}
	if err := layout.CheckObjectFile(raw, desired); err != nil {
		return Part{}, fmt.Errorf("%w: cannot edit %s: %v", backend.ErrConflict, name, err)
	}
	source := &unstructured.Unstructured{}
	if err := sigsyaml.Unmarshal(raw, &source.Object); err != nil {
		return Part{}, fmt.Errorf("%w: cannot read the model manifest at %s", backend.ErrInvalid, name)
	}
	if err := write.Transform(source); err != nil {
		return Part{}, err
	}
	part.Write = []*unstructured.Unstructured{source}
	return part, nil
}
