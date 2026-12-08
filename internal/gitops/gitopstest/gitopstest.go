// Package gitopstest gives the tests of commit mode a discovery client that
// serves the kinds model-manager commits, so gitops-commit's dryrun.Checker
// maps them as on a cluster that serves those APIs.
package gitopstest

import (
	"context"

	"github.com/giantswarm/gitops-commit/dryrun/dryruntest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// Discovery is a discovery client that serves the APIs of the objects
// model-manager commits and of the Flux objects that apply them.
func Discovery() discovery.DiscoveryInterface {
	namespaced := func(name, kind string) metav1.APIResource {
		return metav1.APIResource{Name: name, Kind: kind, Namespaced: true, Verbs: metav1.Verbs{"get", "list", "create", "update", "patch", "delete"}}
	}
	return &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{
			namespaced("secrets", "Secret"),
			namespaced("configmaps", "ConfigMap"),
			{Name: "namespaces", Kind: "Namespace", Verbs: metav1.Verbs{"get", "list", "create", "update", "patch", "delete"}},
		}},
		{GroupVersion: "api.kagent.dev/v1alpha3", APIResources: []metav1.APIResource{namespaced("modelconfigs", "ModelConfig")}},
		{GroupVersion: "kagent.dev/v1alpha3", APIResources: []metav1.APIResource{namespaced("modelconfigs", "ModelConfig")}},
		{GroupVersion: "kagent.dev/v1alpha2", APIResources: []metav1.APIResource{namespaced("modelconfigs", "ModelConfig")}},
		{GroupVersion: "serving.kserve.io/v1alpha1", APIResources: []metav1.APIResource{namespaced("llminferenceservices", "LLMInferenceService")}},
		{GroupVersion: "serving.kserve.io/v1alpha2", APIResources: []metav1.APIResource{namespaced("llminferenceservices", "LLMInferenceService")}},
		{GroupVersion: "helm.toolkit.fluxcd.io/v2", APIResources: []metav1.APIResource{namespaced("helmreleases", "HelmRelease")}},
		{GroupVersion: "source.toolkit.fluxcd.io/v1", APIResources: []metav1.APIResource{namespaced("gitrepositories", "GitRepository"), namespaced("ocirepositories", "OCIRepository")}},
		{GroupVersion: "kustomize.toolkit.fluxcd.io/v1", APIResources: []metav1.APIResource{namespaced("kustomizations", "Kustomization")}},
	}}}
}

// DiscoveryFor is Discovery as the per-call function commit mode takes.
func DiscoveryFor(context.Context) (discovery.DiscoveryInterface, error) {
	return Discovery(), nil
}

// NewFakeDynamicClient is client-go's fake dynamic client over objs, which
// answers the dry runs of dryrun.Checker as the API server does
// (dryruntest.Answer).
func NewFakeDynamicClient(listKinds map[schema.GroupVersionResource]string, objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objs...)
	dryruntest.Answer(client)
	return client
}
