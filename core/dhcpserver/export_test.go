package dhcpserver

import (
	"context"
	"net"

	"github.com/rs/zerolog"
)

// SetListenDHCP replaces the function servers open their connection with,
// and returns a function that restores it.
func SetListenDHCP(f func(l zerolog.Logger, ip net.IP, ifc *net.Interface) (net.PacketConn, error)) (restore func()) {
	orig := listenDHCP
	listenDHCP = f

	return func() { listenDHCP = orig }
}

// SetProbeAddress replaces the functions that servers ask whether a device
// uses an address with: probe for the addresses of the network of an
// interface, and ping for those of other networks. It returns a function that
// restores them.
func SetProbeAddress(probe func(ctx context.Context, ifc *net.Interface, ip, addr net.IP, client net.HardwareAddr) (bool, error), ping func(ctx context.Context, addr net.IP) (bool, error)) (restore func()) {
	origProbe, origPing := probeAddress, pingAddress
	probeAddress, pingAddress = probe, ping

	return func() { probeAddress, pingAddress = origProbe, origPing }
}

// SetHostAddresses replaces the function that returns the IP addresses of
// this host, and returns a function that restores it.
func SetHostAddresses(f func() ([]net.IP, error)) (restore func()) {
	orig := hostAddresses
	hostAddresses = f

	return func() { hostAddresses = orig }
}

// WaitServed waits until the server served the requests it read so far.
func (s *Server) WaitServed() {
	s.dhcpWg.Wait()
}

// InterfaceName returns the name of the interface the server serves its
// subnet on.
func (s *Server) InterfaceName() string {
	return s.iface.Name
}
