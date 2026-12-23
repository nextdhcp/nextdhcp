// Package iface contains utility methods for interacting with
// network interface
package iface

import (
	"fmt"
	"net"
)

// ByIP searches for the network interface that has
// ip assigned to it. The IP address must be the same, IPs in
// the same subnet do not count as a match
func ByIP(ip net.IP) (*net.Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}

		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}

			if ipNet.IP.Equal(ip) {
				return &iface, nil
			}
		}
	}

	return nil, fmt.Errorf("failed to find interface for %s", ip.String())
}

// attachedNetwork is a network that a network interface is attached to, with
// the address of the interface.
type attachedNetwork struct {
	iface *net.Interface
	ipNet *net.IPNet
}

// attachedNetworks returns the networks that ifc is attached to.
func attachedNetworks(ifc *net.Interface) ([]attachedNetwork, error) {
	addrs, err := ifc.Addrs()
	if err != nil {
		return nil, err
	}

	networks := make([]attachedNetwork, 0, len(addrs))
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok {
			networks = append(networks, attachedNetwork{ifc, ipNet})
		}
	}

	return networks, nil
}

// mostSpecific returns the network that contains ip. If several do, for
// example because the network of one interface is part of the network of
// another one, it's the one with the longest prefix, like for IP routing.
func mostSpecific(ip net.IP, networks []attachedNetwork) (found attachedNetwork, ok bool) {
	longest := -1
	for _, n := range networks {
		if ones, _ := n.ipNet.Mask.Size(); n.ipNet.Contains(ip) && ones > longest {
			longest, found = ones, n
		}
	}

	return found, longest >= 0
}

// Contains searches for the network interface that
// contains the given IP address in one of it's attached local networks. If
// several networks contain it, it's the most specific one
func Contains(ip net.IP) (*net.Interface, *net.IPNet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}

	var networks []attachedNetwork
	for _, iface := range ifaces {
		n, err := attachedNetworks(&iface)
		if err != nil {
			return nil, nil, err
		}

		networks = append(networks, n...)
	}

	found, ok := mostSpecific(ip, networks)
	if !ok {
		return nil, nil, fmt.Errorf("failed to find interface with %s", ip.String())
	}

	return found.iface, found.ipNet, nil
}

// ContainsOn is like Contains, but only searches the networks
// of the network interface with the given name
func ContainsOn(name string, ip net.IP) (*net.IPNet, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}

	networks, err := attachedNetworks(iface)
	if err != nil {
		return nil, err
	}

	found, ok := mostSpecific(ip, networks)
	if !ok {
		return nil, fmt.Errorf("interface %s has no network with %s", name, ip.String())
	}

	return found.ipNet, nil
}

// IPv4 returns the first IPv4 address of ifc
func IPv4(ifc *net.Interface) (net.IP, error) {
	networks, err := attachedNetworks(ifc)
	if err != nil {
		return nil, err
	}

	for _, n := range networks {
		if ip := n.ipNet.IP.To4(); ip != nil {
			return ip, nil
		}
	}

	return nil, fmt.Errorf("interface %s has no IPv4 address", ifc.Name)
}

// ByNameOrCIDR first tries to parse a CIDR IP subnet
// notation in value and will fill the IP and IPNet values of
// cfg accordingly. If value is not a valid CIDR notation
// it will assume value is the name of the interface and will
// lookup the IP configuration there. If that fails too, an
// error is returned
func ByNameOrCIDR(value string) (net.IP, *net.IPNet, error) {
	ip, ipNet, err := net.ParseCIDR(value)
	if err == nil {
		return ip, ipNet, nil
	}

	iface, err := net.InterfaceByName(value)
	if err != nil {
		return nil, nil, err
	}

	addr, err := iface.Addrs()
	if err != nil {
		return nil, nil, err
	}

	foundIPv4 := false

	for _, a := range addr {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			// not an IPNet, skip this one
			continue
		}

		if ipn.IP.To4() == nil {
			// not an IPv4 network
			continue
		}

		if foundIPv4 {
			return nil, nil, fmt.Errorf("interface names can only be used with one subnet assigned")
		}

		foundIPv4 = true

		ip = ipn.IP
		ipNet = ipn
	}

	if !foundIPv4 {
		return nil, nil, fmt.Errorf("no usable subnet found")
	}

	return ip, ipNet, nil
}
