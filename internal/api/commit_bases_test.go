package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/giantswarm/model-manager/internal/gitops"
)

// A target path whose kustomization.yaml lists model-manager's directory
// under the deprecated bases key, which Kustomize still builds, lists it: a
// write that keeps files in the directory leaves that kustomization.yaml as
// it is. A second entry under resources would make Kustomize refuse the whole
// target path (an id registered twice).
func TestWireModelInCommitModeLeavesATargetPathThatListsTheDirectoryUnderBases(t *testing.T) {
	const parent = "flux/kustomization.yaml"
	base := map[string][]byte{
		parent:                                  []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nbases:\n- model-manager\n"),
		"flux/model-manager/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- other.yaml\n"),
		"flux/model-manager/other.yaml":         []byte("apiVersion: kagent.dev/v1alpha3\nkind: ModelConfig\nmetadata:\n  name: other\n  namespace: kagent\nspec:\n  provider: Ollama\n  model: other\n"),
	}
	srv, fake, _ := fluxServer(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID), nil)
	fake.AddBranch(labGitops, "main", base)

	text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
	require.False(t, isErr, text)
	var answer struct {
		Commit gitops.Result `json:"commit"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	actions := map[string]string{}
	for _, f := range answer.Commit.Files {
		actions[f.Path] = f.Action
	}
	assert.Equal(t, map[string]string{
		"flux/model-manager/kustomization.yaml": "update",
		"flux/model-manager/qwen3-0-6b.yaml":    "add",
	}, actions, "%s is not changed", parent)
	require.NotEmpty(t, answer.Commit.PullRequest)
	tree := fake.Files(labGitops, answer.Commit.Branch)
	assert.Equal(t, string(base[parent]), string(tree[parent]))

	t.Run("kustomize builds the target path", func(t *testing.T) {
		kustomize, err := exec.LookPath("kustomize")
		if err != nil {
			t.Skip("kustomize is not on PATH")
		}
		dir := t.TempDir()
		for p, content := range tree {
			file := filepath.Join(dir, filepath.FromSlash(p))
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
			require.NoError(t, os.WriteFile(file, content, 0o600))
		}
		out, err := exec.CommandContext(t.Context(), kustomize, "build", filepath.Join(dir, "flux")).Output() //nolint:gosec // the kustomize CLI on PATH, run on the test's own temporary tree
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			require.NoError(t, err, string(exit.Stderr))
		}
		require.NoError(t, err)
		var built []string
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
		for {
			var o unstructured.Unstructured
			err := decoder.Decode(&o.Object)
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			if len(o.Object) > 0 {
				built = append(built, o.GetKind()+" "+o.GetNamespace()+"/"+o.GetName())
			}
		}
		slices.Sort(built)
		assert.Equal(t, []string{"ModelConfig kagent/other", "ModelConfig kagent/qwen3-0-6b"}, built)
	})
}
