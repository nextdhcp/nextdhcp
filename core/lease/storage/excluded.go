package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/nextdhcp/nextdhcp/core/lease"
	dhcpLog "github.com/nextdhcp/nextdhcp/core/log"
)

// exclusions holds the IPv4 addresses of a database that no client gets,
// with the reason for each. They are kept in memory only.
type exclusions struct {
	lock    sync.RWMutex
	reasons map[netip.Addr]string
}

// get returns the reason why no client gets ip, if ip is excluded.
func (e *exclusions) get(ip net.IP) (string, bool) {
	addr, ok := ipv4(ip)
	if !ok {
		return "", false
	}

	e.lock.RLock()
	defer e.lock.RUnlock()

	reason, ok := e.reasons[addr]

	return reason, ok
}

// add excludes ip because of reason. An address that is excluded already
// keeps its reason. It fails if ip isn't an IPv4 address.
func (e *exclusions) add(ip net.IP, reason string) error {
	addr, ok := ipv4(ip)
	if !ok {
		return fmt.Errorf("%w: %s is not an IPv4 address", lease.ErrInvalidAddress, ip)
	}

	e.lock.Lock()
	defer e.lock.Unlock()

	if _, ok := e.reasons[addr]; ok {
		return nil
	}

	if e.reasons == nil {
		e.reasons = make(map[netip.Addr]string)
	}

	e.reasons[addr] = reason

	return nil
}

// excludedAddress handles an IP address that no client gets. A client may
// still have a lease or a reservation of it, from before it was excluded,
// which is released and deleted like the one of any other address.
type excludedAddress struct {
	storedAddress
	reason string
}

// refuse fails with lease.ErrAddressExcluded and the reason. A client that
// has a lease of the address doesn't use it anymore once it asks for an
// address and is refused, so its stored lease or reservation of the address
// is removed, as a client has a single one, and it would keep the client
// from getting another address.
func (a *excludedAddress) refuse(ctx context.Context, cli lease.Client) error {
	l := dhcpLog.With(ctx, a.db.l)
	id := idOf(cli)

	// Database refuses clients without ID, which would delete the entry of
	// any client
	switch err := a.db.store.Delete(ctx, a.ip, id); {
	case err == nil:
		l.Info().Msgf("removed lease or reservation of IP %s for client %s: %s", a.ip, id, a.reason)
	case !IsNotFound(err) && !errors.Is(err, ErrClientMismatch):
		l.Error().Msgf("failed to remove lease or reservation of IP %s, which isn't available to clients: %s", a.ip, err.Error())
	}

	return fmt.Errorf("%w: %s", lease.ErrAddressExcluded, a.reason)
}

func (a *excludedAddress) reserve(ctx context.Context, cli lease.Client) error {
	return a.refuse(ctx, cli)
}

func (a *excludedAddress) leaseTo(ctx context.Context, cli lease.Client, _ time.Duration, _ bool) (time.Duration, error) {
	return 0, a.refuse(ctx, cli)
}

// release removes the lease or reservation of cli, or any if cli is nil. It
// isn't kept on record, as the client can't get the address again.
func (a *excludedAddress) release(ctx context.Context, cli *lease.Client) error {
	var id lease.ClientID
	if cli != nil {
		id = idOf(*cli)
	}

	return a.db.store.Delete(ctx, a.ip, id)
}

// decline removes the lease or reservation of cli, which gives the address
// up, and fails if it's another client's. The address already isn't leased
// to other clients.
func (a *excludedAddress) decline(ctx context.Context, cli lease.Client, _ time.Time) error {
	return a.db.store.Delete(ctx, a.ip, idOf(cli))
}
