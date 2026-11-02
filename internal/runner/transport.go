package runner

import (
	"context"

	"agentrepo/internal/devices"
)

type Transport interface {
	Pair(context.Context, devices.PairInput) (string, error)
	Connect(context.Context, string) (Control, error)
}
type Control interface {
	Send(context.Context, devices.Presence) error
	Receive(context.Context) error
	Close() error
}
