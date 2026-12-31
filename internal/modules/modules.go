// Package modules is the list of features in this build. Adding a feature is one directory
// here and one line below.
package modules

import (
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/pings"
)

// Enabled returns the modules in migration order: one that references another's tables comes
// after it. Every process must get the same configuration.
func Enabled(cfg config.Config) []module.Module {
	var enabled []module.Module
	if cfg.DemoEnabled {
		enabled = append(enabled, pings.Module())
	}
	return enabled
}
