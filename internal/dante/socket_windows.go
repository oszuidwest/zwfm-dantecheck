package dante

import (
	"net/netip"
	"syscall"

	"golang.org/x/sys/windows"
)

// reuseAddr lets Dante Virtual Soundcard and dantecheck use the same port.
func reuseAddr(_, _ string, c syscall.RawConn) error {
	var failed error
	err := c.Control(func(fd uintptr) {
		failed = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_REUSEADDR, 1)
	})
	if err != nil {
		return err
	}
	return failed
}

// bindAddr is the address of the adapter. Windows cannot bind to a multicast group.
func bindAddr(adapter, _ netip.Addr) netip.Addr { return adapter }
