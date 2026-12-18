package backend

import "context"

const ServingUnknown = "Unknown"

type ServingStatusReader interface {
	ServingStatus(ctx context.Context, name, model, endpoint string) string
}
