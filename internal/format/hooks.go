package format

import (
	"context"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

// EnsureRepoHook creates the target repository for git-remote destinations
// whose GitRemote.CreateWith names a provider source. The engine sets it at
// startup (it owns provider construction); formats call it before pushing.
// It must be idempotent: an existing repository is not an error.
var EnsureRepoHook func(ctx context.Context, dest config.Destination, unit model.Unit) error
