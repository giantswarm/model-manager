package api

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

func TestDeprecatedToolsAnswerAsTheirReplacement(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	tools := NewMCPServer(svc, buildinfo.Info{Version: "test"}).ListTools()
	for name, replacement := range deprecatedTools {
		t.Run(name, func(t *testing.T) {
			require.NotContains(t, ToolNames(), name)
			alias, current := tools[name], tools[replacement]
			require.NotNil(t, alias)
			require.NotNil(t, current)
			require.Equal(t, deprecationNotice(replacement), alias.Tool.Description)
			require.Equal(t, current.Tool.Annotations, alias.Tool.Annotations)
		})
	}
}
