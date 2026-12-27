package dhcpserver

import (
	"context"
	"net"
	"time"

	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/log"
	"github.com/nextdhcp/nextdhcp/core/socket"
)

// probeAddress and pingAddress report whether a device uses an IP address:
// probeAddress for the addresses of the network of an interface, and
// pingAddress for those of other networks. Tests replace them so they don't
// need raw sockets.
var (
	probeAddress = socket.ProbeARP
	pingAddress  = socket.ProbeICMP
)

// servingKey is the key of the context value with the context that is canceled
// once the server that received the request stops, see checkContext.
type servingKey struct{}

// checkContext returns the context to check with whether a device uses an
// address, for a request that is served with ctx. It's also canceled once the
// server that received the request stops, whose response can't be sent anymore
// then: a check takes a while, and the server waits for the requests it serves.
// Only the check ends, as the request may still change the lease database.
func checkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)

	serving, ok := ctx.Value(servingKey{}).(context.Context)
	if !ok {
		return ctx, cancel
	}

	stop := context.AfterFunc(serving, cancel)

	return ctx, func() {
		stop()
		cancel()
	}
}

// ignoredDevice returns the hardware address of the device whose answers don't
// count when the server asks whether a device uses ip, which cli may get. It's
// the one of cli if it asks for ip itself, as it may still have the address
// from before. Otherwise there's none: it's more likely another device with
// the same hardware address that answers, like another container on the same
// host, see also lease.Client.RequestedIP.
func ignoredDevice(ip net.IP, cli lease.Client) net.HardwareAddr {
	if ip.Equal(cli.RequestedIP) {
		return cli.HwAddr
	}

	return nil
}

// CheckUnused reports whether no device on the subnet uses ip, a new address
// that a handler reserved for the client cli to offer it. Servers should check
// that before they offer it (RFC 2131, sections 2.2 and 3.1), which takes
// about a second if no device uses the address. It's asked for with ARP, or
// pinged if this host isn't on the subnet. An answer of cli to ARP doesn't
// count if it asks for the address itself, see ignoredDevice.
//
// If a device uses the address, for example as it's configured with it, the
// address isn't leased for a while, like one that a client declined. The
// client doesn't have it reserved anymore, so it can get another one, and a
// warning is logged for the administrator. If the check fails, or is turned
// off with DisableProbe, the address counts as unused, as the client should
// check it too.
func (s *Server) CheckUnused(ctx context.Context, ip net.IP, cli lease.Client) bool {
	if s.DisableProbe {
		return true
	}

	l := log.With(ctx, s.logger)

	used, err := s.isUsed(ctx, ip, cli)
	if err != nil {
		l.Warn().Msgf("failed to check whether a device uses IP %s, which is offered to %s: %s", ip, cli.HwAddr, err.Error())
		return true
	}

	if !used {
		return true
	}

	until, err := s.keepFromClients(ctx, ip, cli)
	if err != nil {
		l.Error().Msgf("not offering IP %s to %s: another device on the network uses it, but it may be offered to other clients: %s", ip, cli.HwAddr, err.Error())

		// a client can't reserve another address as long as it has this one
		if err := s.Database.DeleteReservation(ctx, ip, &cli); err != nil {
			l.Error().Msgf("failed to delete the reservation of IP %s for %s: %s", ip, cli.HwAddr, err.Error())
		}

		return false
	}

	l.Warn().Msgf("not offering IP %s to %s: another device on the network uses it, so it isn't leased until %s", ip, cli.HwAddr, until.Format(time.RFC3339))

	return false
}

// isUsed reports whether a device on the subnet uses ip, which cli may get. An
// answer to a ping doesn't tell which device sent it, so one of cli counts.
func (s *Server) isUsed(ctx context.Context, ip net.IP, cli lease.Client) (bool, error) {
	if s.ProbeAddress == nil {
		ctx, cancel := checkContext(ctx)
		defer cancel()

		return pingAddress(ctx, ip)
	}

	return s.ProbeAddress(ctx, ip, cli)
}
