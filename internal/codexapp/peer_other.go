//go:build !linux || !amd64

package codexapp

import (
	"context"
	"net"
)

func preparePeer(context.Context, string) (func(net.Conn) peerProof, error) {
	return func(net.Conn) peerProof { return peerProof{reason: "executor_platform_unsupported"} }, nil
}
