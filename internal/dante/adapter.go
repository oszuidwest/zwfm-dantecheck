package dante

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
)

// Adapter is a network adapter with its IPv4 address.
type Adapter struct {
	net.Interface
	IP     netip.Addr
	Subnet netip.Prefix
}

// Adapters lists the active adapters with an IPv4 address, without loopback.
func Adapters() ([]Adapter, error) {
	all, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list the network adapters: %w", err)
	}
	var usable []Adapter
	for _, ifi := range all {
		if a, err := newAdapter(ifi); err == nil && ifi.Flags&net.FlagLoopback == 0 {
			usable = append(usable, a)
		}
	}
	return usable, nil
}

// FindAdapter returns the active adapter with this exact name.
func FindAdapter(name string) (Adapter, error) {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return Adapter{}, fmt.Errorf("find the network adapter: %w", err)
	}
	return newAdapter(*ifi)
}

// newAdapter prefers a static or DHCP address over a link-local one.
func newAdapter(ifi net.Interface) (Adapter, error) {
	if ifi.Flags&net.FlagUp == 0 {
		return Adapter{}, errors.New("the network adapter is not connected")
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return Adapter{}, fmt.Errorf("read the addresses of %q: %w", ifi.Name, err)
	}
	var found netip.Prefix
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err == nil && p.Addr().Is4() && (!found.IsValid() || found.Addr().IsLinkLocalUnicast()) {
			found = p
		}
	}
	if !found.IsValid() {
		return Adapter{}, errors.New("the network adapter has no IPv4 address")
	}
	return Adapter{Interface: ifi, IP: found.Addr(), Subnet: found.Masked()}, nil
}

// deviceID is the ID that Dante uses on an adapter with this MAC address.
func deviceID(mac net.HardwareAddr) (string, error) {
	if len(mac) != 6 {
		return "", errors.New("this adapter has no standard MAC address")
	}
	return hex.EncodeToString(mac[:3]) + "fffe" + hex.EncodeToString(mac[3:]), nil
}
