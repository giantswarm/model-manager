package service

import (
	"context"

	"github.com/giantswarm/model-manager/internal/backend"
)

func (s *Service) ServingStatus(ctx context.Context, backendName, name, model, endpoint string) string {
	target, ok := s.lookup(backend.Name(backendName))
	if !ok {
		return backend.ServingUnknown
	}
	reader, ok := target.(backend.ServingStatusReader)
	if !ok {
		return backend.ServingUnknown
	}
	return reader.ServingStatus(ctx, name, model, endpoint)
}
