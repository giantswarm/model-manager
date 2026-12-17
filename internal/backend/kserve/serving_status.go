package kserve

import (
	"context"
	"strings"

	"github.com/giantswarm/model-manager/internal/backend"
)

func (b *Backend) ServingStatus(ctx context.Context, name, model, endpoint string) string {
	settings := b.cfg.settings(ctx)
	object, err := b.getServing(ctx, settings.Namespace, name)
	if err != nil || object == nil {
		return backend.ServingUnknown
	}
	served := parseServed(object, presetIndex{}, settings)
	address := served.agentEndpoint()
	if address.Model != model || strings.TrimRight(address.BaseURL, "/") != strings.TrimRight(endpoint, "/") {
		return backend.ServingUnknown
	}
	if served.Deleting {
		return statusTerminating
	}
	return served.Status
}
