//go:build !linux

package localserver

import (
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/factoryread"
)

func factoryResolver(*bridge.Supervisor) factoryread.Resolver { return nil }
