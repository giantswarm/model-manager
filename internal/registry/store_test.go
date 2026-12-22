package registry

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/wiring"
)

func TestStoreRemoveDeletesOnlyTheDocumentItChecked(t *testing.T) {
	stored := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: backend.DocumentName(backend.NameOllama), Namespace: "default", UID: "u1", ResourceVersion: "7"}}
	client := fake.NewClientset(stored)
	var sent metav1.DeleteOptions
	client.PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		sent = action.(k8stesting.DeleteActionImpl).DeleteOptions
		return true, nil, apierrors.NewConflict(corev1.Resource("configmaps"), stored.Name, nil)
	})
	store := NewStore(func(context.Context) (kubernetes.Interface, error) { return client, nil }, "default")

	removed, err := store.Remove(t.Context(), backend.NameOllama)
	require.ErrorIs(t, err, backend.ErrConflict)
	require.False(t, removed)
	require.NotNil(t, sent.Preconditions)
	require.Equal(t, stored.UID, *sent.Preconditions.UID)
	require.Equal(t, stored.ResourceVersion, *sent.Preconditions.ResourceVersion)
}

func TestStoreApplyLosingACreateIsAConflict(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewAlreadyExists(corev1.Resource("configmaps"), backend.DocumentName(backend.NameOllama))
	})
	store := NewStore(func(context.Context) (kubernetes.Interface, error) { return client, nil }, "default")

	created, err := store.Apply(t.Context(), ollamaDocument(t))
	require.ErrorIs(t, err, backend.ErrConflict)
	require.False(t, created)
}

func TestStoreReplacesADocumentLabelledAsItsOwn(t *testing.T) {
	cm, err := ollamaDocument(t).ConfigMap("default")
	require.NoError(t, err)
	cm.Labels[wiring.ManagedByLabel] = wiring.ManagedByValue
	client := fake.NewClientset(cm)
	store := NewStore(func(context.Context) (kubernetes.Interface, error) { return client, nil }, "default")

	created, err := store.Apply(t.Context(), ollamaDocument(t))
	require.NoError(t, err)
	require.False(t, created)
}

func ollamaDocument(t *testing.T) *backend.Document {
	t.Helper()
	doc := backend.NewDocument(backend.DocumentSpec{Kind: backend.NameOllama, Source: backend.SourcePerson, Endpoint: "http://localhost:11434"})
	require.NoError(t, doc.Validate())
	return doc
}
