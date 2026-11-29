//go:build !linux

package watcher

import (
	"context"

	"github.com/nwgat/efutool/internal/db"
)

func watchNative(ctx context.Context, current *db.Database, opts Options) error {
	return watchPoll(ctx, current, opts)
}
