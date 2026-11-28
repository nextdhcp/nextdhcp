package socket

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/mdlayher/packet"
	interfaces "github.com/nextdhcp/nextdhcp/core/utils/iface"
	"github.com/rs/zerolog"
)

var (
	rawListenPacket = func(iface *net.Interface) (net.PacketConn, error) {
		// TODO(ppacher): use the BPF filter support to drop not-DHCP related
		// packets
		return packet.Listen(iface, packet.Raw, 0x800, nil)
	}

	udpListenPacket = func(ip net.IP, port int) (net.PacketConn, error) {
		return net.ListenUDP("udp4", &net.UDPAddr{
			IP:   ip,
			Port: port,
		})
	}

	// interfaceByIndex looks up the interface of a DHCPConn that reported
	// that the network is down. Tests replace it.
	interfaceByIndex = net.InterfaceByIndex

	// netDownDelay is how long ReadFrom waits before it reads again from an
	// interface that is down, so that it never spins on that error.
	netDownDelay = time.Second
)

// ListenDHCP starts listening for DHCP requests on the given IP and interface
// It opens a UDP and a AF_PACKET socket for communication
func ListenDHCP(l zerolog.Logger, ip net.IP, iface *net.Interface) (net.PacketConn, error) {
	// If not interface is provided try to lookup the correct one
	if iface == nil {
		var err error
		iface, err = interfaces.ByIP(ip)
		if err != nil {
			return nil, err
		}
	}

	udp, err := udpListenPacket(ip, dhcpv4.ServerPort)
	if err != nil {
		return nil, err
	}

	r, err := rawListenPacket(iface)
	if err != nil {
		_ = udp.Close()
		return nil, err
	}

	p := &DHCPConn{
		udp:   udp,
		raw:   r,
		iface: iface,
		ip:    ip,
		l:     l,
	}

	p.wg.Add(1)
	go p.discardUDP()

	return p, nil
}

// DHCPConn implements net.PacketConn but utilizes a standard UDP and
// and AF_PACKET socket
type DHCPConn struct {
	udp    net.PacketConn // used for routable unicasts
	raw    net.PacketConn // used for directed (w/o ARP) unicasts
	iface  *net.Interface // the interface the raw PacketConn is bound to
	ip     net.IP         // the listening IP for the udp PacketConn
	wg     sync.WaitGroup
	closed atomic.Bool // set once Close has been called
	l      zerolog.Logger
}

// Close will close both the UDP and the AF_PACKET socket and
// will return the first error encountered
func (p *DHCPConn) Close() error {
	p.closed.Store(true)

	firstErr := p.udp.Close()

	secondErr := p.raw.Close()
	if secondErr != nil && firstErr == nil {
		firstErr = secondErr
	}

	// wait for discardUDP to finish
	p.wg.Wait()

	return firstErr
}

// LocalAddr implements the PacketConn interface and returns
// the local address of the UDP socket
func (p *DHCPConn) LocalAddr() net.Addr {
	return p.udp.LocalAddr()
}

// ReadFrom implements the PacketConn interface and calls
// ReadFrom on the underlying AF_PACKET socket
func (p *DHCPConn) ReadFrom(b []byte) (int, net.Addr, error) {
	buf := make([]byte, 4096)
	for {
		n, _, err := p.raw.ReadFrom(buf)

		if n > 0 {
			payload, addr, ok := extractUDPPayloads(dhcpv4.ServerPort, buf[:n])
			if ok {
				if len(b) < len(payload) {
					return 0, nil, fmt.Errorf("buffer size too small")
				}

				copy(b, payload)
				return len(payload), addr, err
			}
		}

		if err != nil {
			if p.closed.Load() {
				// The AF_PACKET socket reports reads on a closed socket as
				// "use of closed file" or EBADF. Report net.ErrClosed instead,
				// like other net.PacketConn implementations do.
				return 0, nil, &net.OpError{Op: "read", Net: "packet", Source: p.raw.LocalAddr(), Err: net.ErrClosed}
			}

			// The AF_PACKET socket reports once that its interface was
			// taken down, and receives again when the interface is up
			// again. So keep reading, unless the interface is gone: a
			// socket of a removed interface never receives again.
			if errors.Is(err, syscall.ENETDOWN) && p.ifaceExists() {
				p.l.Warn().Msgf("[socket] interface %s is down: receiving requests again once it is up", p.iface.Name)
				time.Sleep(netDownDelay)

				continue
			}

			return 0, nil, err
		}
	}
}

// ifaceExists reports whether the interface the AF_PACKET socket is bound to
// still exists.
func (p *DHCPConn) ifaceExists() bool {
	ifc, err := interfaceByIndex(p.iface.Index)

	return err == nil && ifc.Name == p.iface.Name
}

// WriteTo sends a packet to the given addr. If addr is a *Addr the AF_PACKET
// socket will be choosen. Otherwise, for e.g. net.UDPAddr, the underlying UDP
// packet conn will be used.
// It implements the PacketConn interface
func (p *DHCPConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if r, ok := addr.(*Addr); ok {
		srcMAC := p.iface.HardwareAddr
		srcIP := p.ip

		// r.Local is usually the destination of the request being answered.
		// Only reply from it if the request was sent to our IP: it may also
		// be a broadcast address, or the address of another host or of
		// another server on the same interface for frames that were not
		// meant for us.
		if r.Local.IP.Equal(p.ip) && isUnicastMAC(r.Local.MAC) {
			srcMAC = r.Local.MAC
		}

		p.l.Debug().Msgf("[socket] sending directed (raw) unicast %s (%s) -> %s (%s)", srcIP, srcMAC, r.IP, r.MAC)

		// FIXME(ppacher): Ports are currenty hardcoded in PreparePacket
		payload, err := PreparePacket(srcMAC, srcIP, r.MAC, r.IP, b)
		if err != nil {
			return 0, err
		}

		// The raw socket reports the length of the whole frame; report how
		// much of b was sent instead.
		if _, err := p.raw.WriteTo(payload, &packet.Addr{
			HardwareAddr: r.MAC,
		}); err != nil {
			return 0, err
		}

		return len(b), nil
	}

	p.l.Debug().Msgf("[socket] sending (routed) UDP response %s -> %s", p.udp.LocalAddr(), addr)
	return p.udp.WriteTo(b, addr)
}

// isUnicastMAC reports whether mac is set and is not a broadcast or
// multicast address.
func isUnicastMAC(mac net.HardwareAddr) bool {
	return len(mac) > 0 && mac[0]&0x01 == 0
}

// SetDeadline implements the PacketConn interface
// but is not yet implemented
func (p *DHCPConn) SetDeadline(t time.Time) error {
	// TODO(ppacher): can we use p.udp.SetDeadline and p.raw.SetDeadline instead?
	// If, we need to check for any deadline errors in discardUDP()
	firstErr := p.SetReadDeadline(t)
	if secondErr := p.SetWriteDeadline(t); secondErr != nil && firstErr == nil {
		firstErr = secondErr
	}

	return firstErr
}

// SetReadDeadline implements the PacketConn interface
func (p *DHCPConn) SetReadDeadline(t time.Time) error {
	return p.raw.SetReadDeadline(t)
}

// SetWriteDeadline implements the PacketConn interface
func (p *DHCPConn) SetWriteDeadline(t time.Time) error {
	firstErr := p.raw.SetWriteDeadline(t)
	if secondErr := p.udp.SetWriteDeadline(t); secondErr != nil && firstErr == nil {
		firstErr = secondErr
	}

	return firstErr
}

func (p *DHCPConn) discardUDP() {
	defer p.wg.Done()

	buf := make([]byte, 1024)

	for {
		_, _, err := p.udp.ReadFrom(buf)
		if err != nil {
			if opErr, ok := err.(*net.OpError); ok {
				if opErr.Timeout() || opErr.Temporary() {
					continue
				}
			}

			return
		}
	}
}

var _ net.PacketConn = &DHCPConn{}
