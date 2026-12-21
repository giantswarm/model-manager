package modelconfig

import (
	"context"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	apov1alpha1 "github.com/giantswarm/agent-platform-operator/api/v1alpha1"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"

	"github.com/giantswarm/model-manager/internal/backend"
)

const (
	apiVersion   = "kagent.dev/v1alpha2"
	installation = "kagent"
	acme         = "acme"
	acmeNS       = "agents-acme"
	acmeUID      = "u-1"
)

var mcGVR = schema.GroupVersionResource{Group: "kagent.dev", Version: "v1alpha2", Resource: "modelconfigs"}

func modelConfig(ns, name string, spec map[string]any, annotations map[string]string, conditions ...any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetAPIVersion(apiVersion)
	u.SetKind("ModelConfig")
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetAnnotations(annotations)
	if len(conditions) > 0 {
		u.Object["status"] = map[string]any{"conditions": conditions}
	}
	return u
}

func acmeOrganization() *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"spec":   map[string]any{"capabilities": map[string]any{"agentPlatform": map[string]any{"enabled": true}}},
		"status": map[string]any{"namespaces": []any{map[string]any{"capability": "agentPlatform", "name": acmeNS}}},
	}}
	u.SetAPIVersion("security.giantswarm.io/v1alpha1")
	u.SetKind("Organization")
	u.SetName(acme)
	u.SetUID(acmeUID)
	return u
}

// reviews answers the caller's access reviews with allow.
func reviews(cs *fake.Clientset, allow func(*authorizationv1.ResourceAttributes) bool) {
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		review.Status.Allowed = allow(review.Spec.ResourceAttributes)
		return true, review, nil
	})
}

func service(t *testing.T, allow func(*authorizationv1.ResourceAttributes) bool, objects ...runtime.Object) *Service {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		mcGVR: "ModelConfigList",
		orgv1alpha1.GroupVersion.WithResource("organizations"): "OrganizationList",
	}, objects...)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: acmeNS, Labels: map[string]string{
		apov1alpha1.OrganizationLabel: acme, apov1alpha1.OrganizationUIDLabel: acmeUID,
	}}}
	own := &toolkitk8s.Clients{Dynamic: dyn, Clientset: fake.NewClientset(ns)}
	callerCS := fake.NewClientset()
	reviews(callerCS, allow)
	caller := &toolkitk8s.Clients{Dynamic: dyn, Clientset: callerCS}
	s, err := New(Config{
		Own:                   own,
		Callers:               func(context.Context) (*toolkitk8s.Clients, error) { return caller, nil },
		InstallationNamespace: installation,
		APIVersion:            func() string { return apiVersion },
		ChatGPTLogin:          func(context.Context) (bool, error) { return true, nil },
	})
	require.NoError(t, err)
	return s
}

func everything(*authorizationv1.ResourceAttributes) bool { return true }

func TestListInstallation(t *testing.T) {
	s := service(t, everything,
		modelConfig(installation, "sonnet", map[string]any{ // #nosec G101 -- Secret and key names, no secret value
			"provider": "Anthropic", "model": "claude-sonnet", "apiKeySecret": "anthropic-key", "apiKeySecretKey": "API_KEY",
			"anthropic": map[string]any{"maxTokens": int64(8192), "promptCaching": true, "cacheTTL": "5m"},
		}, map[string]string{DefaultAnnotation: "true", toolkitk8s.DisplayNameAnnotation: "Sonnet"},
			map[string]any{"type": "Accepted", "status": "True", "message": "ok"},
			map[string]any{"type": "ResolvedRefs", "status": "False"}),
		modelConfig(installation, "codex", map[string]any{
			"provider": "OpenAI", "model": "gpt-5", "openAI": map[string]any{"credentialType": "chatgptOAuth", "apiFormat": "responses"}, // #nosec G101 -- a credential type name, not a credential
		}, nil),
		modelConfig(acmeNS, "elsewhere", map[string]any{"provider": "OpenAI"}, nil),
	)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	require.Equal(t, installation, place.Namespace)

	list, err := s.ListModelConfigs(t.Context(), place)
	require.NoError(t, err)
	require.Len(t, list.ModelConfigs, 2)

	codex, sonnet := list.ModelConfigs[0], list.ModelConfigs[1]
	require.Equal(t, "codex", codex.Name)
	require.True(t, codex.Subscription)
	require.False(t, codex.Default)
	require.Nil(t, codex.Accepted)

	require.Equal(t, "sonnet", sonnet.Name)
	require.True(t, sonnet.Default)
	require.False(t, sonnet.Subscription)
	require.Equal(t, "Sonnet", sonnet.DisplayName)
	require.Equal(t, "anthropic-key", sonnet.CredentialSecret)
	require.Equal(t, "API_KEY", sonnet.CredentialKey)
	require.Equal(t, int64(8192), sonnet.MaxTokens)
	require.True(t, *sonnet.PromptCaching)
	require.Equal(t, "5m", sonnet.CacheTTL)
	require.True(t, *sonnet.Accepted)
	require.Equal(t, "ok", sonnet.Message)
	require.False(t, *sonnet.ResolvedRefs)

	require.True(t, *list.Permissions.CreateModelConfigs)
	require.True(t, *sonnet.Permissions.UpdateModelConfig)
	require.True(t, *sonnet.Permissions.DeleteModelConfig)
}

func TestListNoDefaultWhenSeveralMarked(t *testing.T) {
	marked := map[string]string{DefaultAnnotation: "true"}
	s := service(t, everything,
		modelConfig(installation, "a", map[string]any{"provider": "OpenAI"}, marked),
		modelConfig(installation, "b", map[string]any{"provider": "OpenAI"}, marked),
	)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	list, err := s.ListModelConfigs(t.Context(), place)
	require.NoError(t, err)
	for _, mc := range list.ModelConfigs {
		require.False(t, mc.Default, mc.Name)
	}
}

func TestListOrganization(t *testing.T) {
	member := func(a *authorizationv1.ResourceAttributes) bool { return a.Namespace == acmeNS && a.Verb != "delete" }
	s := service(t, member, acmeOrganization(),
		modelConfig(acmeNS, "gemini", map[string]any{"provider": "Gemini", "model": "gemini-3"}, nil),
		modelConfig(installation, "sonnet", map[string]any{"provider": "Anthropic"}, nil),
	)
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)
	require.Equal(t, acmeNS, place.Namespace)

	list, err := s.ListModelConfigs(t.Context(), place)
	require.NoError(t, err)
	require.Len(t, list.ModelConfigs, 1)
	require.Equal(t, "gemini", list.ModelConfigs[0].Name)
	require.Nil(t, list.ModelConfigs[0].PromptCaching, "Gemini has no prompt caching setting")
	require.True(t, *list.ModelConfigs[0].Permissions.UpdateModelConfig)
	require.False(t, *list.ModelConfigs[0].Permissions.DeleteModelConfig)
}

func TestListOrganizationPreservesARefusedCallerToken(t *testing.T) {
	service := service(t, everything, acmeOrganization())
	place, err := service.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	caller.PrependReactor("list", "modelconfigs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewUnauthorized("credential expired")
	})

	_, err = service.ListModelConfigs(t.Context(), place)
	require.True(t, apierrors.IsUnauthorized(err), "%v", err)
	require.NotErrorIs(t, err, backend.ErrUnavailable)
}

func TestPlacePreservesOnlyCallerUnauthorizedErrors(t *testing.T) {
	t.Run("service account reads", func(t *testing.T) {
		manager := service(t, everything, acmeOrganization())
		manager.cfg.Own.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewUnauthorized("service account credential expired")
		})
		_, err := manager.Place(t.Context(), organization.Owner{Organization: acme})
		require.ErrorIs(t, err, backend.ErrUnavailable)
		require.False(t, apierrors.IsUnauthorized(err), "%v", err)
	})
	t.Run("caller access review", func(t *testing.T) {
		manager := service(t, everything, acmeOrganization())
		caller, err := manager.cfg.Callers(t.Context())
		require.NoError(t, err)
		caller.Clientset.(*fake.Clientset).PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewUnauthorized("caller credential expired")
		})
		_, err = manager.Place(t.Context(), organization.Owner{Organization: acme})
		require.True(t, apierrors.IsUnauthorized(err), "%v", err)
	})
}
func TestPlaceRefusals(t *testing.T) {
	nobody := func(*authorizationv1.ResourceAttributes) bool { return false }
	s := service(t, nobody, acmeOrganization())

	_, err := s.Place(t.Context(), organization.Owner{Public: true})
	require.ErrorIs(t, err, backend.ErrInvalid)

	_, err = s.Place(t.Context(), organization.Owner{Organization: acme})
	require.ErrorIs(t, err, backend.ErrNotFound, "an organization the caller is not admitted to is not found")

	_, err = s.Place(t.Context(), organization.Owner{Organization: "other"})
	require.ErrorIs(t, err, backend.ErrNotFound)
}
