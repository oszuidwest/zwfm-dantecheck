//go:build !windows

package dante

import (
	"net/netip"
	"syscall"
)

// reuseAddr is not needed here: Go itself shares the port of a multicast group.
var reuseAddr func(_, _ string, _ syscall.RawConn) error

func bindAddr(_, group netip.Addr) netip.Addr { return group }
