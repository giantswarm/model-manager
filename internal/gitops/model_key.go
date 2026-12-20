package gitops

import (
	"context"
	"errors"
	"fmt"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/model-manager/internal/backend"
)

type ModelKeyTarget struct {
	Location   provenance.Location
	Recipients []string
}

type EncryptedModelKey struct {
	Target ModelKeyTarget
	Name   string
	Key    string
	File   []byte
}

// ModelKeyTarget is where a new model key's encrypted Secret goes and whom it
// is encrypted for: the location of the namespace's objects, or explicit when
// their Flux provenance gives none.
func (c *Committer) ModelKeyTarget(ctx context.Context, namespace, exampleSecret string, existing *unstructured.Unstructured, explicit Target) (ModelKeyTarget, error) {
	loc, err := c.locate(ctx, Part{Namespace: namespace, Existing: existing}, explicit)
	if err != nil {
		return ModelKeyTarget{}, err
	}
	var grant *GitHubUserAccessToken
	if c.user != nil {
		grant, err = c.user(ctx)
		if err != nil {
			return ModelKeyTarget{}, err
		}
	}
	if grant == nil || grant.Token == "" {
		return ModelKeyTarget{}, fmt.Errorf("%w: commit mode requires your GitHub authorization", ErrAuthRequired)
	}
	remote, err := c.remote(grant.Token)
	if err != nil {
		return ModelKeyTarget{}, c.commitError(err)
	}
	base, err := c.head(ctx, remote, make(map[provenance.Location]string), loc)
	if err != nil {
		return ModelKeyTarget{}, err
	}
	config, err := remote.ReadFile(ctx, loc.Repository, base, layout.SOPSConfigFile)
	if err != nil && !errors.Is(err, forge.ErrFileNotFound) {
		return ModelKeyTarget{}, c.commitError(err)
	}
	encryptor, err := sopsenc.New(config)
	if err != nil {
		return ModelKeyTarget{}, fmt.Errorf("%w: %s needs a usable %s for the model key", backend.ErrConflict, loc.Repository, layout.SOPSConfigFile)
	}
	path := loc.directory().ObjectFile("Secret", exampleSecret)
	recipients, err := encryptor.Recipients(path)
	if err != nil || len(recipients) == 0 {
		return ModelKeyTarget{}, fmt.Errorf("%w: %s has no age recipients for %s", backend.ErrConflict, layout.SOPSConfigFile, path)
	}
	return ModelKeyTarget{Location: loc.Location, Recipients: recipients}, nil
}

func (c *Committer) planModelKey(ctx context.Context, remote Remote, loc location, base, namespace string, key *EncryptedModelKey) (string, error) {
	if key.Target.Location != loc.Location {
		return "", fmt.Errorf("%w: the GitOps target changed after key entry", backend.ErrConflict)
	}
	secret, err := sopsenc.InspectSecret(key.File)
	if err != nil || secret.Name != key.Name || secret.Namespace != namespace || len(secret.Keys) != 1 || secret.Keys[0] != key.Key {
		return "", fmt.Errorf("%w: credential-api returned an unexpected encrypted Secret", backend.ErrConflict)
	}
	path := loc.directory().ObjectFile("Secret", key.Name)
	raw, err := remote.ReadFile(ctx, loc.Repository, base, path)
	if err != nil && !errors.Is(err, forge.ErrFileNotFound) {
		return "", c.commitError(err)
	}
	if raw != nil {
		return "", fmt.Errorf("%w: %s already exists in %s", backend.ErrConflict, path, loc.Repository)
	}
	return path, nil
}
