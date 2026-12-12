//go:build !linux

package agent

import (
	"context"
	"errors"
)

func (l *Linux) DisplayStatus(context.Context) (bool, bool) { return false, false }

func (l *Linux) SetDisplayPower(context.Context, bool) error {
	return errors.New("display power control is only supported on Linux")
}

func (l *Linux) WatchInput(ctx context.Context, _ func()) {
	<-ctx.Done()
}
