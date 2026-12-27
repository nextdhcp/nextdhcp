package dhcpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/nextdhcp/nextdhcp/core/log"
)

// declineTime is how long an IP address that another device uses isn't leased,
// as a client declined it or as the server found out itself. The device may
// have it configured, so other clients would find it in use too. If the device
// is a client whose lease the server doesn't know, it gets the address when it
// renews the lease.
const declineTime = time.Hour

// release serves req, a DHCPRELEASE that no handler served: the client's
// address isn't leased to it anymore (RFC 2131, section 4.3.4), whichever
// handler leased it, also if none assigns the address anymore. It returns
// ErrNoResponse, or the error if releasing the address fails, for example as
// it's leased to another client.
func (s *Server) release(ctx context.Context, req *dhcpv4.DHCPv4) error {
	l := log.With(ctx, s.logger)
	cli, ip := lease.ClientOf(req), req.ClientIPAddr

	switch err := s.Database.Release(ctx, ip, &cli); {
	case storage.IsNotFound(err):
		l.Info().Msgf("%s released IP %s, which isn't leased", cli.HwAddr, ip)
	case err != nil:
		return fmt.Errorf("failed to release IP %s for %s: %w", ip, cli.HwAddr, err)
	default:
		l.Info().Msgf("%s released IP %s", cli.HwAddr, ip)
	}

	return ErrNoResponse
}

// decline serves req, a DHCPDECLINE that no handler served: another device on
// the network uses the address that the client got. The address isn't leased
// for declineTime, and a warning is logged for the administrator (RFC 2131,
// section 4.3.3). It returns ErrNoResponse, or the error if declining the
// address fails, for example as it's leased to another client.
func (s *Server) decline(ctx context.Context, req *dhcpv4.DHCPv4) error {
	l := log.With(ctx, s.logger)
	cli, ip := lease.ClientOf(req), req.RequestedIPAddress()

	until, err := s.keepFromClients(ctx, ip, cli)
	if err != nil {
		return fmt.Errorf("failed to decline IP %s for %s, which another device uses: %w", ip, cli.HwAddr, err)
	}

	l.Warn().Msgf("declined IP %s of %s: another device on the network uses it, so it isn't leased until %s", ip, cli.HwAddr, until.Format(time.RFC3339))

	return ErrNoResponse
}

// keepFromClients keeps ip, which is leased to cli or reserved for it, but used
// by another device, from being leased for declineTime. The lease or
// reservation of cli ends. It returns when the address is available again.
func (s *Server) keepFromClients(ctx context.Context, ip net.IP, cli lease.Client) (until time.Time, err error) {
	decliner, ok := s.Database.(lease.Decliner)
	if !ok {
		return until, fmt.Errorf("the lease database (%T) can't keep it from being leased", s.Database)
	}

	until = time.Now().Add(declineTime)

	return until, decliner.Decline(ctx, ip, cli, until)
}

// withdrawOffer frees the address that the server offered to the client that
// sent req, a DHCPREQUEST that selects the offer of another server: the
// client declined the one of this server (RFC 2131, section 3.1). The address
// of a lease that the client has isn't freed. The freed one stays on record for
// the client, like that of an offer that expired: it may be the address that
// the client had before, which it gets again if no other client got it.
func (s *Server) withdrawOffer(ctx context.Context, req *dhcpv4.DHCPv4) {
	finder, ok := s.Database.(lease.ClientFinder)
	if !ok {
		return
	}

	cli := lease.ClientOf(req)
	records, err := finder.ClientRecords(ctx, cli)

	for _, r := range records {
		if !r.Leased && r.Expires != nil && time.Now().Before(*r.Expires) {
			err = errors.Join(err, s.Database.Release(ctx, r.IP, &cli))
		}
	}

	// the reservation expires soon anyway
	if err != nil {
		s.logger.Debug().Msgf("failed to free the address offered to %s: %s", cli.HwAddr, err.Error())
	}
}
