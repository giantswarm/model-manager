package kserve

import (
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
)

func TestServingStatusReadsOnlyTheMatchingWorkload(t *testing.T) {
	f := newFixture(t)
	obj := f.pendingLLMISVC(t.Context(), "tiny")
	settings := f.b.cfg.settings(t.Context())
	address := parseServed(obj, presetIndex{}, settings).agentEndpoint()
	f.dyn.ClearActions()

	require.Equal(t, statusNotReady, f.b.ServingStatus(t.Context(), "tiny", address.Model, address.BaseURL))
	actions := f.dyn.Actions()
	require.Len(t, actions, 1)
	require.Equal(t, "get", actions[0].GetVerb())
	require.Equal(t, llmisvcGVR, actions[0].GetResource())
	require.Equal(t, "tiny", actions[0].(k8stesting.GetAction).GetName())
	require.Equal(t, backend.ServingUnknown, f.b.ServingStatus(t.Context(), "tiny", "other-model", address.BaseURL))

	f.dyn.PrependReactor("get", llmisvcGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(llmisvcGVR.GroupResource(), "tiny", nil)
	})
	require.Equal(t, backend.ServingUnknown, f.b.ServingStatus(t.Context(), "tiny", address.Model, address.BaseURL))
}
