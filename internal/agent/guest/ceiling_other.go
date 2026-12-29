//go:build !linux

package guest

import (
	"errors"
	"net"
)

// platformBootID is reported by Linux guests only.
func platformBootID() string { return "" }

// rootPeer refuses everyone: only Linux nodes hold back kubelet.
func rootPeer(net.Conn) error { return errors.ErrUnsupported }
