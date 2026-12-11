package gitx

import (
	"fmt"
	"os/exec"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

// New selects a git engine according to cfg.Engine:
//
//   - "system": the git binary (cfg.Binary or git on PATH); fails if absent.
//   - "builtin": the pure-Go engine.
//   - "auto" (or empty): system git when available, otherwise builtin.
//     Callers can detect the fallback through Engine.Name().
func New(cfg config.Git) (Engine, error) {
	switch cfg.Engine {
	case "system":
		return NewSystem(cfg)
	case "builtin":
		return NewBuiltin(cfg), nil
	case "", "auto":
		if s, err := NewSystem(cfg); err == nil {
			return s, nil
		}
		return NewBuiltin(cfg), nil
	default:
		return nil, fmt.Errorf("unknown git engine %q (valid: auto, system, builtin)", cfg.Engine)
	}
}

func findGit(bin string) (string, error) {
	if bin == "" {
		bin = "git"
	}
	p, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("git binary %q not found: %w", bin, err)
	}
	return p, nil
}

func timeoutOf(cfg config.Git) time.Duration {
	if cfg.Timeout > 0 {
		return cfg.Timeout.D()
	}
	return 6 * time.Hour
}
