package registry

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/backend/ollama"
)

func TestLoadUsesBackendDocumentRevisionForInstance(t *testing.T) {
	doc := backend.NewDocument(backend.DocumentSpec{Kind: backend.NameOllama, Endpoint: "http://ollama:11434", Source: backend.SourcePerson})
	configMap, err := doc.ConfigMap("models")
	require.NoError(t, err)
	configMap.UID = "original"
	configMap.ResourceVersion = "1"

	registry := Registry{build: func(doc *backend.Document, instance string) (backend.Backend, error) {
		options := doc.Options(backend.Options{})
		options.Instance = instance
		return ollama.Factory(options)
	}}
	first, _, err := registry.load(configMap)
	require.NoError(t, err)
	second, _, err := registry.load(configMap.DeepCopy())
	require.NoError(t, err)
	require.NotEmpty(t, first.Instance(t.Context()))
	require.Equal(t, first.Instance(t.Context()), second.Instance(t.Context()))

	configMap.ResourceVersion = "2"
	revised, _, err := registry.load(configMap)
	require.NoError(t, err)
	require.NotEqual(t, first.Instance(t.Context()), revised.Instance(t.Context()))

	configMap.UID = "replacement"
	replacement, _, err := registry.load(configMap)
	require.NoError(t, err)
	require.NotEqual(t, revised.Instance(t.Context()), replacement.Instance(t.Context()))
}
