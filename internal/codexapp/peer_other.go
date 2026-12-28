//go:build !linux || !amd64

package codexapp

import "net"

func localPeer(net.Conn, string) peerProof { return peerProof{} }
