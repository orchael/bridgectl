//go:build !linux || !amd64

package codexapp

import "net"

func preparePeer(string) func(net.Conn) peerProof {
	return func(net.Conn) peerProof { return peerProof{reason: "executor_platform_unsupported"} }
}
