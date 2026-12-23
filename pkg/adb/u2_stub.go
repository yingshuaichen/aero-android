package adb

import (
	"context"

	"github.com/yingshuaichen/aero-android/pkg/protocol"
)

// GetU2Toasts is populated by the resident zero-install aero-u2 client (added in v0.2.0).
// In v0.1.0 it returns an empty slice cleanly until aero-u2.dex is launched.
func (c *Client) GetU2Toasts(ctx context.Context, serial string) ([]protocol.AndroidToastEvent, error) {
	return c.getU2ToastsImpl(ctx, serial)
}

var defaultGetU2Toasts = func(_ context.Context, _ *Client, _ string) ([]protocol.AndroidToastEvent, error) {
	return []protocol.AndroidToastEvent{}, nil
}

func (c *Client) getU2ToastsImpl(ctx context.Context, serial string) ([]protocol.AndroidToastEvent, error) {
	return defaultGetU2Toasts(ctx, c, serial)
}
