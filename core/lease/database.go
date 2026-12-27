package lease

import (
	"context"
	"errors"
	"net"
	"time"
)

var (
	// ErrAddressInUse indicates that the requested IP address is already bound to a different client
	ErrAddressInUse = errors.New("IP is already used by a different client")

	// ErrAddressReserved indicates that the requested IP address is already reserved for a different client
	ErrAddressReserved = errors.New("IP is already reserved for a different client")

	// ErrNoIPAvailable indicates that no usable IP address have been found
	ErrNoIPAvailable = errors.New("no IP address is available")

	// ErrInvalidAddress indicates that the IP address is invalid
	ErrInvalidAddress = errors.New("invalid IP address")

	// ErrStaticReservation indicates that the IP address is statically
	// reserved, which only the configuration can change
	ErrStaticReservation = errors.New("IP is statically reserved")

	// ErrNoHardwareAddress indicates that the client has neither a client
	// identifier nor a hardware address, which lease databases identify
	// clients by
	ErrNoHardwareAddress = errors.New("client has neither a client identifier nor a hardware address")

	// ErrAddressExcluded indicates that the IP address is excluded from
	// the addresses that clients get, for example because the server uses
	// it itself
	ErrAddressExcluded = errors.New("IP is not available to clients")
)

// Database describes a lease database interface
type Database interface {
	// Leases returns all registered and not-yet-released IP address
	// leases. IP leases that are already expired are returned as well
	Leases(context.Context) ([]Lease, error)

	// ReservedAddresses returns a slice of currently reserved IP
	// addresses. These addresses will not be used when search for
	// available addresses. Reservations that already expired are
	// returned as well
	ReservedAddresses(context.Context) (ReservedAddressList, error)

	// Reserve tries to reserve the IP address for a client
	// If the IP address is already reserved for a different client,
	// and those reservation has not expired an error is returned.
	// If theres no reservation for the IP (or it has expired),
	// a new reservation is stored. Note that it is not possible
	// to increase the expiration time of an existing,
	// not-yet-expired, reservation
	Reserve(context.Context, net.IP, Client) error

	// Lease an IP address for a client. The IP address must
	// either already be leased to the client or have been reserved
	// for it. if renew is set, the lease time will always be
	// updated. Otherwise, the lease time will only be updated if
	// the IP address was only reserved for the client, or if the
	// lease expired or less than a second of it remains, as lease
	// times are sent in whole seconds. The returned lease time indicates
	// the active lease time either with or without renewal. Any
	// pending reservation for this IP address will be removed
	Lease(context.Context, net.IP, Client, time.Duration, bool) (time.Duration, error)

	// Release releases a previous client IP address lease. If no
	// such lease exists the list of reserved IP addresses is
	// checked and any reservation for the client is removed. If a
	// client is given, the lease or reservation is only released if
	// it belongs to that client, so that clients can't release the
	// addresses of other clients. The database may keep the address
	// on record for that client, as a reservation that expired, until
	// another client gets it
	Release(context.Context, net.IP, *Client) error

	// DeleteReservation deletes a IP address reservation
	DeleteReservation(context.Context, net.IP, *Client) error
}

// StaticReserver is implemented by lease databases that support static
// reservations, which the static plugin needs for the addresses it assigns.
type StaticReserver interface {
	// ReserveStatic reserves the IPv4 address of r for its client,
	// identified by its hardware address, for as long as the database
	// is open, like a static address configured for the client: Reserve
	// and Lease fail with ErrAddressReserved for the IP address and any
	// other client, and remove that client's stored lease or
	// reservation of it, which the client doesn't use once it is
	// refused. For the client, Reserve succeeds without storing a
	// reservation, and Lease stores the lease like any other, so that
	// the address stays leased to the client until the lease expires if
	// the static reservation is removed, and removes the client's lease
	// or reservation of another address, which it gave up. While
	// another client has a lease of the address that hasn't expired,
	// from before it was reserved, which that client may still use,
	// Reserve and Lease fail with ErrAddressReserved for the client
	// too. Static reservations are kept in memory only, so they must be
	// made again whenever the database is opened. Release succeeds for
	// a statically reserved IP address, removing other clients' stored
	// leases and reservations of it but not the static reservation, and
	// its client's lease only if that client is given. Given a client,
	// Release fails, like for any other address, if the stored lease or
	// reservation belongs to another client. DeleteReservation fails with
	// ErrStaticReservation, and ReservedAddresses returns static
	// reservations without an expiration time. ReserveStatic fails if r
	// has an expiration time, or if the IP address or the client
	// already has a different static reservation
	ReserveStatic(context.Context, ReservedAddress) error

	// RemoveStaticConflicts removes other clients' stored reservations
	// and expired leases of statically reserved IP addresses, which
	// they don't use, and which would keep the addresses from their
	// clients. Other clients' leases that haven't expired are kept, as
	// those clients may still use them, until those clients ask for an
	// address and are refused. The leases and reservations of other IP
	// addresses for a client with a static reservation are kept too, as
	// the client uses its lease until it tries to renew it. DHCP
	// servers call RemoveStaticConflicts once they serve, so nothing
	// is removed if they fail to start
	RemoveStaticConflicts(context.Context) error
}

// Decliner is implemented by lease databases that can keep an IP address
// from being leased for a while, which the range plugin needs for the
// addresses that clients decline.
type Decliner interface {
	// Decline keeps the IP address from being leased or reserved to any
	// client until the given time, as cli, which has a lease or
	// reservation of it, found that another device on the network uses
	// it. Only a client that renews its lease of the address gets it: it
	// already uses the address, so it's that device, whose lease the
	// database doesn't know. The lease or reservation of cli is removed,
	// as cli gives the address up. Decline fails if the address isn't leased or reserved
	// to cli. If it's statically reserved for cli, the static reservation
	// is kept, so cli gets the address again once the time passed, or
	// once Release is called for the address without a client, as no
	// device uses it anymore. The static reservation of another client
	// already keeps an address from other clients, so Decline only
	// removes the lease or reservation of cli.
	Decline(ctx context.Context, ip net.IP, cli Client, until time.Time) error
}

// ClientRecord is a record that a lease database has of a client: an IP
// address that is leased to the client or reserved for it.
type ClientRecord struct {
	// IP is the IP address
	IP net.IP

	// Leased is whether the address is leased to the client, also if
	// the lease expired. If not, it is only reserved for the client:
	// offered to it, or its static address
	Leased bool

	// Expires is when the lease or the reservation expires. It is nil
	// for a static reservation, which doesn't expire
	Expires *time.Time
}

// Current reports whether the record tells which address the client has at
// the time now: its static address, or an address that is leased to it
// until later. An address that was only offered to the client, or whose
// lease expired, doesn't: the client may have got another address since,
// from another DHCP server.
func (r ClientRecord) Current(now time.Time) bool {
	return r.Expires == nil || r.Leased && now.Before(*r.Expires)
}

// ClientFinder is implemented by lease databases that can tell which
// records they have of a client. DHCP servers need them to answer a client
// that asks for the address it remembers without naming a server, which
// they only do if they have a record of the client (RFC 2131, section
// 4.3.2).
type ClientFinder interface {
	// ClientRecords returns the records the database has of cli: the IP
	// address that is leased to it or reserved for it, and its static
	// address, which its hardware address has, each if it has one. Leases
	// and reservations that expired are returned as well, as long as the
	// database has them. An address that only its hardware address has,
	// and not its ID, is one of them if cli asks for it, as another client
	// may have the same hardware address, see Client.RequestedIP. There are
	// no records of a client without ID and hardware address
	ClientRecords(ctx context.Context, cli Client) ([]ClientRecord, error)
}

// Key is a key used to associate a Database with
// a context.Context
type Key struct{}

// GetDatabase returns the lease database assigned to ctx
func GetDatabase(ctx context.Context) Database {
	val := ctx.Value(Key{})
	if val == nil {
		return nil
	}

	db := val.(Database)
	return db
}

// WithDatabase returns a new context that has the given database
// assigned
func WithDatabase(ctx context.Context, db Database) context.Context {
	return context.WithValue(ctx, Key{}, db)
}
