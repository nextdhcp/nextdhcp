package dhcpserver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/nextdhcp/nextdhcp/core/log"
)

// declineTime is how long an IP address that a client declined isn't leased.
// The device that uses it may have it configured, so another client would
// find it in use too.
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

	decliner, ok := s.Database.(lease.Decliner)
	if !ok {
		return fmt.Errorf("%s declined IP %s, which another device uses, but the lease database (%T) can't keep it from being leased", cli.HwAddr, ip, s.Database)
	}

	until := time.Now().Add(declineTime)
	if err := decliner.Decline(ctx, ip, cli, until); err != nil {
		return fmt.Errorf("failed to decline IP %s for %s: %w", ip, cli.HwAddr, err)
	}

	l.Warn().Msgf("declined IP %s of %s: another device on the network uses it, so it isn't leased until %s", ip, cli.HwAddr, until.Format(time.RFC3339))

	return ErrNoResponse
}

// withdrawOffer frees the address that the server offered to the client that
// sent req, a DHCPREQUEST that selects the offer of another server: the
// client declined the one of this server (RFC 2131, section 3.1). The address
// of a lease that the client has isn't freed.
func (s *Server) withdrawOffer(ctx context.Context, req *dhcpv4.DHCPv4) {
	finder, ok := s.Database.(lease.ClientFinder)
	if !ok {
		return
	}

	cli := lease.ClientOf(req)
	records, err := finder.ClientRecords(ctx, cli)

	for _, r := range records {
		if !r.Leased && r.Expires != nil && time.Now().Before(*r.Expires) {
			err = errors.Join(err, s.Database.DeleteReservation(ctx, r.IP, &cli))
		}
	}

	// the reservation expires soon anyway
	if err != nil {
		s.logger.Debug().Msgf("failed to free the address offered to %s: %s", cli.HwAddr, err.Error())
	}
}
