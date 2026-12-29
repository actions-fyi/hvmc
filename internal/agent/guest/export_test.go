package guest

import "net"

// AllowPeersForTest replaces the check that a process on the agent's socket
// runs as root.
func AllowPeersForTest(s *Service, f func(net.Conn) error) { s.peerAllowed = f }

// RootPeerForTest is the production check.
var RootPeerForTest = rootPeer
