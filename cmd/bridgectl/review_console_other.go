//go:build !linux || !amd64

package main

import "github.com/orchael/bridgectl/internal/localserver"

func trustedConsole() bool                 { return false }
func runReviewConsole(*localserver.Server) {}
