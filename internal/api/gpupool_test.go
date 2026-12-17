package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
)

func TestGPUPoolFromArguments(t *testing.T) {
	pool, err := gpuPoolFrom("", nil)
	require.NoError(t, err)
	assert.Nil(t, pool)

	pool, err = gpuPoolFrom("nvidia.com/gpu:NoSchedule", map[string]string{"giantswarm.io/machine-pool": "c1-gpu01", "tier": "a"})
	require.NoError(t, err)
	assert.Equal(t, &backend.GPUPool{
		Taint:        &backend.Taint{Key: "nvidia.com/gpu", Effect: "NoSchedule"},
		NodeSelector: map[string]string{"giantswarm.io/machine-pool": "c1-gpu01", "tier": "a"},
	}, pool)

	pool, err = gpuPoolFrom("dedicated=llm", nil)
	require.NoError(t, err)
	assert.Equal(t, &backend.Taint{Key: "dedicated", Value: "llm"}, pool.Taint, "a value without an effect")
	assert.Nil(t, pool.NodeSelector)

	_, err = gpuPoolFrom(":NoSchedule", nil)
	assert.ErrorContains(t, err, "kserve.gpuPool.taint")
}

func TestLegacySelectorParsing(t *testing.T) {
	selector, err := parseSelector("giantswarm.io/machine-pool=c1-gpu01, tier=a")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"giantswarm.io/machine-pool": "c1-gpu01", "tier": "a"}, selector)

	selector, err = parseSelector("")
	require.NoError(t, err)
	assert.Nil(t, selector)

	_, err = parseSelector("no-equals")
	assert.ErrorContains(t, err, "gpuPoolNodeSelector")
}
