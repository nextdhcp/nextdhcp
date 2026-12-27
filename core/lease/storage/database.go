package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/nextdhcp/nextdhcp/core/lease"
	dhcpLog "github.com/nextdhcp/nextdhcp/core/log"
	"github.com/rs/zerolog"
)

// Database implements lease.Database
type Database struct {
	// lock is held while an entry of the storage is looked up and then
	// changed, so that messages that are served at the same time, like the
	// copies of one that several relay agents forward, don't interfere
	lock sync.Mutex

	store    LeaseStorage
	l        zerolog.Logger
	static   staticReservations
	excluded exclusions
}

// idOf returns the ID that storages identify cli by.
func idOf(cli lease.Client) lease.ClientID {
	if cli.ID != "" {
		return cli.ID
	}

	return lease.HardwareAddrID(cli.HwAddr)
}

// NewDatabase creates a new database that uses store for persistence. It
// discards the errors it logs until a logger is set with SetLogger.
func NewDatabase(store LeaseStorage) *Database {
	return &Database{store: store}
}

// SetLogger sets the logger that db logs errors to.
func (db *Database) SetLogger(l zerolog.Logger) {
	db.l = l
}

// Leases returns all IP address leases
func (db *Database) Leases(ctx context.Context) ([]lease.Lease, error) {
	ips, err := db.store.ListIPs(ctx)
	if err != nil {
		return nil, err
	}

	leases := make([]lease.Lease, 0, len(ips))
	for _, ip := range ips {
		cli, leased, expiration, err := db.store.FindByIP(ctx, ip)
		if err != nil {
			if err == context.Canceled || err == context.DeadlineExceeded {
				return nil, err
			}

			db.l.Error().Msgf("An error occured while loading IP lease for %s: %s", ip.String(), err.Error())
			continue
		}

		if !leased {
			continue
		}

		leases = append(leases, lease.Lease{
			Client: lease.Client{
				ID: cli,
			},
			Expires: expiration,
			Address: ip,
		})
	}

	return leases, nil
}

// ReservedAddresses returns all IP address leases
func (db *Database) ReservedAddresses(ctx context.Context) (lease.ReservedAddressList, error) {
	ips, err := db.store.ListIPs(ctx)
	if err != nil {
		return nil, err
	}

	leases := make(lease.ReservedAddressList, 0, len(ips))
	for _, ip := range ips {
		cli, leased, expiration, err := db.store.FindByIP(ctx, ip)
		if err != nil {
			if err == context.Canceled || err == context.DeadlineExceeded {
				return nil, err
			}

			db.l.Error().Msgf("An error occured while loading IP reservation for %s: %s", ip.String(), err.Error())
			continue
		}

		if leased {
			continue
		}

		leases = append(leases, lease.ReservedAddress{
			Client: lease.Client{
				ID: cli,
			},
			Expires: &expiration,
			IP:      ip,
		})
	}

	return append(leases, db.static.list()...), nil
}

// addressHandler reserves, leases and releases one IP address: Database
// decides once how to handle an address, and then calls its handler, an
// excludedAddress for an excluded address, a staticAddress for a statically
// reserved address and a storedAddress for any other.
type addressHandler interface {
	reserve(ctx context.Context, cli lease.Client) error
	leaseTo(ctx context.Context, cli lease.Client, leaseTime time.Duration, renew bool) (time.Duration, error)
	release(ctx context.Context, cli *lease.Client) error
	deleteReservation(ctx context.Context, cli *lease.Client) error
	decline(ctx context.Context, cli lease.Client, until time.Time) error
}

// address returns the handler of ip.
func (db *Database) address(ip net.IP) addressHandler {
	if reason, ok := db.excluded.get(ip); ok {
		// storages store addresses in their 4 byte form
		return &excludedAddress{storedAddress: storedAddress{db: db, ip: ip.To4()}, reason: reason}
	}

	if r, ok := db.static.get(ip); ok {
		return &staticAddress{db: db, r: r}
	}

	return &storedAddress{db: db, ip: ip}
}

// identify fails with lease.ErrNoHardwareAddress if cli has neither an ID nor
// a hardware address: all such clients would share their leases, and storages
// don't check whose entry they delete for the empty client ID such a client
// has. Otherwise, it makes sure that the entry of the client is stored for its
// ID, see adopt.
func (db *Database) identify(ctx context.Context, cli *lease.Client) error {
	if cli == nil {
		return nil
	}

	if idOf(*cli) == "" {
		return lease.ErrNoHardwareAddress
	}

	return db.adopt(ctx, *cli)
}

// adopt gives cli, which is identified by the client identifier it sends, the
// lease or reservation that is stored for its hardware address, if it asks for
// the address, unless it has one of its own. Such an entry is from a computer
// with that hardware address that didn't send an identifier, like cli before
// it was configured to, or from a NextDHCP that identified all clients by
// their hardware addresses. So the client keeps the address that it uses. If
// it doesn't ask for the address, the entry may be the one of another client
// that shares the hardware address, see lease.Client.RequestedIP.
func (db *Database) adopt(ctx context.Context, cli lease.Client) error {
	id, hwID := idOf(cli), lease.HardwareAddrID(cli.HwAddr)
	if hwID == "" || hwID == id {
		return nil
	}

	ip, leased, expiration, err := db.store.FindByID(ctx, hwID)
	switch {
	case IsNotFound(err):
		return nil
	case err != nil:
		return err
	case !ip.Equal(cli.RequestedIP):
		return nil
	}

	// the lease of a static address is stored for the hardware address
	if r, ok := db.static.get(ip); ok && lease.HardwareAddrID(r.HwAddr) == hwID {
		return nil
	}

	switch _, _, _, err := db.store.FindByID(ctx, id); {
	case err == nil:
		return nil
	case !IsNotFound(err):
		return err
	}

	l := dhcpLog.With(ctx, db.l)
	l.Debug().Msgf("the entry of IP %s for client %s is now the one of client %s", ip, hwID, id)

	// storages can't change the client of an entry
	if err := db.deleteEntry(ctx, ip, hwID); err != nil {
		return err
	}

	return db.store.Create(ctx, ip, id, leased, expiration)
}

// Reserve implements lease.Database. It fails with
// lease.ErrNoHardwareAddress for a client without ID and hardware address.
func (db *Database) Reserve(ctx context.Context, ip net.IP, cli lease.Client) error {
	db.lock.Lock()
	defer db.lock.Unlock()

	if err := db.identify(ctx, &cli); err != nil {
		return err
	}

	return db.address(ip).reserve(ctx, cli)
}

// Lease implements lease.Database. It fails with lease.ErrNoHardwareAddress
// for a client without ID and hardware address.
func (db *Database) Lease(ctx context.Context, ip net.IP, cli lease.Client, leaseTime time.Duration, renew bool) (time.Duration, error) {
	db.lock.Lock()
	defer db.lock.Unlock()

	if err := db.identify(ctx, &cli); err != nil {
		return 0, err
	}

	return db.address(ip).leaseTo(ctx, cli, leaseTime, renew)
}

// Release implements lease.Database. Given a client, it fails with
// ErrClientMismatch if the lease or reservation belongs to another client,
// and with lease.ErrNoHardwareAddress if the client has neither an ID nor a
// hardware address.
func (db *Database) Release(ctx context.Context, ip net.IP, cli *lease.Client) error {
	db.lock.Lock()
	defer db.lock.Unlock()

	if err := db.identify(ctx, cli); err != nil {
		return err
	}

	return db.address(ip).release(ctx, cli)
}

// DeleteReservation implements lease.Database. Given a client without ID and
// hardware address, it fails with lease.ErrNoHardwareAddress.
func (db *Database) DeleteReservation(ctx context.Context, ip net.IP, cli *lease.Client) error {
	db.lock.Lock()
	defer db.lock.Unlock()

	if err := db.identify(ctx, cli); err != nil {
		return err
	}

	return db.address(ip).deleteReservation(ctx, cli)
}

// Decline implements lease.Decliner. It fails with ErrClientMismatch if the
// address is leased or reserved to another client, and with
// lease.ErrNoHardwareAddress for a client without ID and hardware address.
func (db *Database) Decline(ctx context.Context, ip net.IP, cli lease.Client, until time.Time) error {
	db.lock.Lock()
	defer db.lock.Unlock()

	if err := db.identify(ctx, &cli); err != nil {
		return err
	}

	return db.address(ip).decline(ctx, cli, until)
}

// ClientRecords implements lease.ClientFinder. The lease or the reservation
// that is stored for the client comes before its static reservation. If it has
// none of its own, that's the one that is stored for its hardware address, if
// the client asks for its address, see adopt, or if it's the static one. The
// database has no records of a client without ID and hardware address.
func (db *Database) ClientRecords(ctx context.Context, cli lease.Client) ([]lease.ClientRecord, error) {
	db.lock.Lock()
	defer db.lock.Unlock()

	id, hwID := idOf(cli), lease.HardwareAddrID(cli.HwAddr)
	static, hasStatic := db.static.forClient(hwID)

	var records []lease.ClientRecord
	for _, stored := range []lease.ClientID{id, hwID} {
		if stored == "" || len(records) > 0 {
			continue
		}

		ip, leased, expiration, err := db.store.FindByID(ctx, stored)
		switch {
		case IsNotFound(err):
			continue
		case err != nil:
			return nil, err
		}

		if stored == id || ip.Equal(cli.RequestedIP) || hasStatic && ip.Equal(static.IP) {
			records = append(records, lease.ClientRecord{
				IP:      append(net.IP(nil), ip...),
				Leased:  leased,
				Expires: &expiration,
			})
		}
	}

	if hasStatic {
		records = append(records, lease.ClientRecord{IP: append(net.IP(nil), static.IP...)})
	}

	return records, nil
}

// declinedID returns the client ID of the reservation that keeps the
// declined IP address ip from being leased. No client has it, as the ID of a
// client is made of its client identifier or its hardware address, and
// storages hold one entry per client ID, so each address has its own.
func declinedID(ip net.IP) lease.ClientID {
	return lease.ClientID("declined " + ip.String())
}

// Exclude keeps the IPv4 address ip from clients for as long as the database
// is open, because of reason, which is part of error and log messages, like
// "it is the address of the server". Reserve, Lease and ReserveStatic fail
// for an excluded address with an error that wraps lease.ErrAddressExcluded
// and gives the reason. A client may still have a lease or a reservation of
// the address, from before it was excluded: Reserve and Lease remove it when
// they refuse the client, which doesn't use the address anymore once it is
// refused, and Release and DeleteReservation remove it like the one of any
// other address. So does Decline, without storing that the address must not
// be leased for a while, as it isn't leased anyway. Exclusions are kept in
// memory only, so they must be made again whenever the database is opened.
// Exclude fails if ip isn't an IPv4 address or is statically reserved.
func (db *Database) Exclude(ip net.IP, reason string) error {
	if r, ok := db.static.get(ip); ok {
		return fmt.Errorf("IP %s is statically reserved for client %s", r.IP, idOf(r.Client))
	}

	return db.excluded.add(ip, reason)
}

// ReserveStatic implements lease.StaticReserver. It fails with
// lease.ErrAddressExcluded for an excluded IP address.
func (db *Database) ReserveStatic(ctx context.Context, r lease.ReservedAddress) error {
	if reason, ok := db.excluded.get(r.IP); ok {
		return fmt.Errorf("%w: %s", lease.ErrAddressExcluded, reason)
	}

	if err := db.static.add(r); err != nil {
		return err
	}

	l := dhcpLog.With(ctx, db.l)
	l.Debug().Msgf("statically reserved IP %s for client %s", r.IP, r.HwAddr)

	return nil
}

// RemoveStaticConflicts implements lease.StaticReserver
func (db *Database) RemoveStaticConflicts(ctx context.Context) error {
	db.lock.Lock()
	defer db.lock.Unlock()

	var errs []error
	for _, r := range db.static.list() {
		// a lease of another client that hasn't expired may still be in use
		a := staticAddress{db: db, r: r}
		if err := a.prepare(ctx, nil); err != nil && !errors.Is(err, lease.ErrAddressReserved) {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// dropExpired removes the entry that the client id has for another address
// than ip, if it expired, so that the client can get ip: storages hold one
// entry per client, and the client doesn't use the other address anymore. It
// fails with ErrDuplicateClientID if that entry hasn't expired.
func (db *Database) dropExpired(ctx context.Context, ip net.IP, id lease.ClientID) error {
	other, _, expiration, err := db.store.FindByID(ctx, id)
	switch {
	case IsNotFound(err):
		return nil
	case err != nil:
		return err
	case other.Equal(ip):
		return nil
	case time.Now().Before(expiration):
		return &ErrDuplicateClientID{ClientID: id, IP: other}
	}

	l := dhcpLog.With(ctx, db.l)
	l.Debug().Msgf("removing expired entry of IP %s for client %s, which gets IP %s", other, id, ip)

	return db.deleteEntry(ctx, other, id)
}

// takeOver removes the lease or reservation of ip for the client existing,
// which expired or keeps a declined address from being leased, so that the
// client id can get the address. Storages can't change the client of an entry.
// It keeps the entry, and fails with ErrDuplicateClientID, if the client id
// can't get the address anyway, as it has another one.
func (db *Database) takeOver(ctx context.Context, ip net.IP, existing, id lease.ClientID) error {
	if err := db.dropExpired(ctx, ip, id); err != nil {
		return err
	}

	l := dhcpLog.With(ctx, db.l)
	l.Debug().Msgf("removing entry of IP %s for client %s", ip, existing)

	return db.deleteEntry(ctx, ip, existing)
}

// create stores an entry of ip for the client id, in place of an expired one
// that the client has for another address.
func (db *Database) create(ctx context.Context, ip net.IP, id lease.ClientID, leased bool, expiration time.Time) error {
	if err := db.dropExpired(ctx, ip, id); err != nil {
		return err
	}

	return db.store.Create(ctx, ip, id, leased, expiration)
}

// endEntry ends the lease or reservation of ip for the client id: it becomes
// a reservation that expired, so other clients can get the address, but the
// address stays on record for the client as long as none does. It fails with
// ErrClientMismatch if the lease or reservation belongs to another client.
func (db *Database) endEntry(ctx context.Context, ip net.IP, id lease.ClientID) error {
	existing, _, _, err := db.store.FindByIP(ctx, ip)
	switch {
	case err != nil:
		return err
	case existing != id:
		return ErrClientMismatch
	}

	// storages may round the time up to a whole second
	return db.store.Update(ctx, ip, id, false, time.Now().Add(-time.Second))
}

// deleteEntry deletes the lease or reservation of ip for the client id from
// the storage, unless it's already gone.
func (db *Database) deleteEntry(ctx context.Context, ip net.IP, id lease.ClientID) error {
	if err := db.store.Delete(ctx, ip, id); err != nil && !IsNotFound(err) {
		return err
	}

	return nil
}

// offerTime is how long an address is reserved for a client that it was
// offered to, which is how long the client has to request it.
const offerTime = time.Minute

// storedAddress handles an IP address whose leases and reservations are only
// stored.
type storedAddress struct {
	db *Database
	ip net.IP
}

func (a *storedAddress) reserve(ctx context.Context, cli lease.Client) error {
	db, ip := a.db, a.ip
	l := dhcpLog.With(ctx, db.l)

	id := idOf(cli)

	existing, leased, expiration, err := db.store.FindByIP(ctx, ip)
	if err != nil && !IsNotFound(err) {
		l.Debug().Msgf("failed to query IP storage for %s: %s", ip, err.Error())
		return err
	}

	if err == nil && existing != id {
		// IP address either leased or reserved for a different client
		if time.Now().Before(expiration) {
			l.Debug().Msgf("address %s already reserved for %s", ip, existing)
			return lease.ErrAddressReserved
		}

		// the entry of the other client expired, so reserve the IP address
		// for this client instead
		if err := db.takeOver(ctx, ip, existing, id); err != nil {
			return err
		}
	} else if err == nil {
		// The IP address is already leased or reserved for this client
		if time.Now().Before(expiration) {
			l.Debug().Msgf("IP %s already reserved for %s", ip.String(), id)
			return nil
		}

		// Its lease or reservation expired, so other clients could get the
		// address. A lease becomes a reservation until the client leases
		// the address again
		l.Debug().Msgf("reserving IP %s for client %s again (leased = %v)", ip, id, leased)

		return db.store.Update(ctx, ip, id, false, time.Now().Add(offerTime))
	}

	return db.create(ctx, ip, id, false, time.Now().Add(offerTime))
}

func (a *storedAddress) leaseTo(ctx context.Context, cli lease.Client, leaseTime time.Duration, renew bool) (time.Duration, error) {
	db, ip := a.db, a.ip
	l := dhcpLog.With(ctx, db.l)

	id := idOf(cli)

	existing, leased, expiration, err := db.store.FindByIP(ctx, ip)
	if err != nil && !IsNotFound(err) {
		l.Error().Msgf("failed to query lease storage for %s: %s", ip.String(), err.Error())
		return 0, err
	}

	if err == nil { // There's an existing lease/reservation for that IP
		if existing == id {
			// A reservation of the client becomes a lease with the full lease
			// time, and so does its lease if it's renewed or expired.
			// Otherwise the client keeps the lease it has, unless less than a
			// second remains: lease times are sent in whole seconds, so the
			// client would be told 0.
			remaining := time.Until(expiration)
			if !leased || renew || remaining < time.Second {
				newExpiration := time.Now().Add(leaseTime)
				l.Debug().Msgf("updating existing lease for IP %s (expiration=%s new-expiration=%s)", ip.String(), expiration, newExpiration)
				return leaseTime, db.store.Update(ctx, ip, id, true, newExpiration)
			}

			l.Debug().Msgf("using existing lease for IP %s", ip.String())

			return remaining, nil
		}

		switch {
		case renew && existing == declinedID(ip):
			// A client that renews its lease already uses the address, so
			// it's the device that the address was declined for
			l.Info().Msgf("IP %s was declined, but client %s already uses it", ip, id)

		case time.Now().Before(expiration):
			// IP address already leased for a different client
			// we must not overwrite it if it's still valid
			l.Debug().Msgf("IP %s already leased for client %s", ip.String(), existing)
			return 0, lease.ErrAddressReserved

		default:
			// IP lease already expired so we can take it over
			l.Info().Msgf("IP %s entry for client %s expired, overwritting (leased = %v)", ip, existing, leased)
		}

		if err := db.takeOver(ctx, ip, existing, id); err != nil {
			return 0, err
		}

		// fallthrough
	}

	if err := db.create(ctx, ip, id, true, time.Now().Add(leaseTime)); err != nil {
		l.Error().Msgf("failed to lease IP %s for client %s: %s", ip.String(), id, err.Error())
		return 0, err
	}
	l.Debug().Msgf("leased IP %s for client %s", ip.String(), id)

	return leaseTime, nil
}

// release ends the lease or reservation of cli, which stays on record, as a
// server should retain the parameters of a client that releases its address,
// to use them again (RFC 2131, section 4.3.4). Without a client, it removes
// any entry.
func (a *storedAddress) release(ctx context.Context, cli *lease.Client) error {
	if cli == nil {
		return a.db.store.Delete(ctx, a.ip, "")
	}

	return a.db.endEntry(ctx, a.ip, idOf(*cli))
}

// decline removes the lease or reservation of cli, which fails if it's
// another client's, and reserves the address until then for the client ID of
// declined addresses, so that it's not leased.
func (a *storedAddress) decline(ctx context.Context, cli lease.Client, until time.Time) error {
	if err := a.db.store.Delete(ctx, a.ip, idOf(cli)); err != nil {
		return err
	}

	return a.db.store.Create(ctx, a.ip, declinedID(a.ip), false, until)
}

func (a *storedAddress) deleteReservation(ctx context.Context, cli *lease.Client) error {
	var id lease.ClientID
	if cli != nil {
		id = idOf(*cli)
	}

	stored, leased, _, err := a.db.store.FindByIP(ctx, a.ip)
	if err != nil {
		return err
	}

	if id != "" && id != stored {
		return ErrClientMismatch
	}

	if leased {
		return errors.New("reservation not found")
	}

	return a.db.store.Delete(ctx, a.ip, id)
}

// Interface guards
var (
	_ lease.Database       = (*Database)(nil)
	_ lease.StaticReserver = (*Database)(nil)
	_ lease.ClientFinder   = (*Database)(nil)
	_ addressHandler       = (*storedAddress)(nil)
	_ addressHandler       = (*staticAddress)(nil)
)
