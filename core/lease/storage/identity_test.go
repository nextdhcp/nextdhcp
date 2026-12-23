package storage_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var identityMAC = net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}

// owner returns the ID of the client that store has ip for, or an empty one
// if it has no entry for ip.
func owner(t *testing.T, store storage.LeaseStorage, ip net.IP) lease.ClientID {
	t.Helper()

	id, _, _, err := store.FindByIP(context.Background(), ip)
	if storage.IsNotFound(err) {
		return ""
	}
	require.NoError(t, err)

	return id
}

// TestClientIdentity checks that the database tells clients apart by their
// IDs, not by their hardware addresses (RFC 2131, section 4.2).
func TestClientIdentity(t *testing.T) {
	ctx := context.Background()
	first := lease.Client{HwAddr: identityMAC, ID: "id:01"}
	second := lease.Client{HwAddr: identityMAC, ID: "id:02"}
	ip, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		// two clients with the same hardware address
		_, err := db.Lease(ctx, ip, first, time.Hour, false)
		require.NoError(t, err)
		_, err = db.Lease(ctx, ip, second, time.Hour, true)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)
		assert.ErrorIs(t, db.Reserve(ctx, ip, second), lease.ErrAddressReserved)
		assert.ErrorIs(t, db.Release(ctx, ip, &second), storage.ErrClientMismatch)
		assert.ErrorIs(t, db.Decline(ctx, ip, second, time.Now()), storage.ErrClientMismatch)
		_, err = db.Lease(ctx, otherIP, second, time.Hour, false)
		require.NoError(t, err)

		// a client whose hardware address changed, or that has none
		for _, mac := range []net.HardwareAddr{{0x00, 0x00, 0x00, 0x00, 0x00, 0x09}, nil} {
			moved := lease.Client{HwAddr: mac, ID: first.ID}

			leaseTime, err := db.Lease(ctx, ip, moved, 2*time.Hour, true)
			require.NoError(t, err)
			assert.Equal(t, 2*time.Hour, leaseTime)

			records, err := db.ClientRecords(ctx, moved)
			require.NoError(t, err)
			require.Len(t, records, 1)
			assert.Equal(t, ip.String(), records[0].IP.String())
		}

		assert.Equal(t, first.ID, owner(t, store, ip))
		assert.Equal(t, second.ID, owner(t, store, otherIP))
	})
}

// TestAdoptHardwareAddress checks that a client that sends a client
// identifier gets the lease that is stored for its hardware address, from
// before it sent one, or from a NextDHCP that identified all clients by their
// hardware addresses, if it asks for its address, so that it doesn't lose it.
func TestAdoptHardwareAddress(t *testing.T) {
	ctx := context.Background()
	hwID := lease.HardwareAddrID(identityMAC)
	ip, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}
	client := lease.Client{HwAddr: identityMAC, ID: "id:01", RequestedIP: ip}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}, ID: "id:02", RequestedIP: ip}
	expires := time.Now().Add(time.Hour)

	for name, tc := range map[string]struct {
		call  func(t *testing.T, db *storage.Database)
		owner lease.ClientID // of the address afterwards
	}{
		"records": {
			call: func(t *testing.T, db *storage.Database) {
				records, err := db.ClientRecords(ctx, client)
				require.NoError(t, err)
				require.Len(t, records, 1)
				assert.Equal(t, ip.String(), records[0].IP.String())
				assert.True(t, records[0].Leased)

				records, err = db.ClientRecords(ctx, other)
				require.NoError(t, err)
				assert.Empty(t, records)
			},
			owner: hwID,
		},
		"lease": {
			call: func(t *testing.T, db *storage.Database) {
				remaining, err := db.Lease(ctx, ip, client, 5*time.Hour, false)
				require.NoError(t, err)
				assert.InDelta(t, time.Hour, remaining, float64(5*time.Second))
			},
			owner: client.ID,
		},
		"reserve": {
			call: func(t *testing.T, db *storage.Database) {
				require.NoError(t, db.Reserve(ctx, ip, client))
			},
			owner: client.ID,
		},
		"release": {
			call: func(t *testing.T, db *storage.Database) {
				require.NoError(t, db.Release(ctx, ip, &client))
				require.NoError(t, db.Reserve(ctx, ip, other))
			},
			owner: other.ID,
		},
		"decline": {
			call: func(t *testing.T, db *storage.Database) {
				require.NoError(t, db.Decline(ctx, ip, client, expires))
			},
			owner: "declined 10.0.0.1",
		},
		"another client": {
			call: func(t *testing.T, db *storage.Database) {
				_, err := db.Lease(ctx, ip, other, time.Hour, true)
				assert.ErrorIs(t, err, lease.ErrAddressReserved)
				assert.ErrorIs(t, db.Release(ctx, ip, &other), storage.ErrClientMismatch)
			},
			owner: hwID,
		},
		// it's the lease of a client without identifier then
		"client with a lease": {
			call: func(t *testing.T, db *storage.Database) {
				_, err := db.Lease(ctx, otherIP, lease.Client{ID: client.ID}, time.Hour, false)
				require.NoError(t, err)
				_, err = db.Lease(ctx, ip, client, time.Hour, true)
				assert.ErrorIs(t, err, lease.ErrAddressReserved)
			},
			owner: hwID,
		},
	} {
		t.Run(name, func(t *testing.T) {
			forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
				require.NoError(t, store.Create(ctx, ip, hwID, true, expires))

				tc.call(t, storage.NewDatabase(store))
				assert.Equal(t, tc.owner, owner(t, store, ip))
			})
		})
	}
}

// TestSharedHardwareAddress checks that a client that sends a client
// identifier doesn't get the lease of another client with the same hardware
// address, which sends none, like a container that of its host. Only a client
// that asks for the address itself has it, see TestAdoptHardwareAddress.
func TestSharedHardwareAddress(t *testing.T) {
	ctx := context.Background()
	host := lease.NewClient(identityMAC)
	ip, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}

	for name, requested := range map[string]net.IP{"no address": nil, "another address": otherIP} {
		t.Run(name, func(t *testing.T) {
			container := lease.Client{HwAddr: identityMAC, ID: "id:01", RequestedIP: requested}

			forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
				db := storage.NewDatabase(store)
				_, err := db.Lease(ctx, ip, host, time.Hour, false)
				require.NoError(t, err)

				records, err := db.ClientRecords(ctx, container)
				require.NoError(t, err)
				assert.Empty(t, records)

				assert.ErrorIs(t, db.Reserve(ctx, ip, container), lease.ErrAddressReserved)
				_, err = db.Lease(ctx, ip, container, time.Hour, true)
				assert.ErrorIs(t, err, lease.ErrAddressReserved)
				assert.ErrorIs(t, db.Release(ctx, ip, &container), storage.ErrClientMismatch)
				assert.ErrorIs(t, db.Decline(ctx, ip, container, time.Now().Add(time.Hour)), storage.ErrClientMismatch)

				// it gets an address of its own, and the host keeps its lease
				assert.NoError(t, db.Reserve(ctx, otherIP, container))
				_, err = db.Lease(ctx, otherIP, container, time.Hour, false)
				assert.NoError(t, err)
				_, err = db.Lease(ctx, ip, host, time.Hour, true)
				assert.NoError(t, err)

				assert.Equal(t, host.ID, owner(t, store, ip))
				assert.Equal(t, container.ID, owner(t, store, otherIP))
			})
		})
	}
}

// TestStaticClientIdentity checks that the client of a static address is
// identified by its hardware address, whatever client identifier it sends, as
// RFC 4361, section 6.3, allows: the administrator assigned the address to
// the hardware address. A computer may send different identifiers, or none,
// for example while it boots from the network and once it runs.
func TestStaticClientIdentity(t *testing.T) {
	ctx := context.Background()
	staticIP, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}
	hwID := lease.HardwareAddrID(identityMAC)

	booting := lease.Client{HwAddr: identityMAC, ID: "id:01"}
	running := lease.Client{HwAddr: identityMAC, ID: "id:02"}
	stranger := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}, ID: running.ID}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		// before it is assigned the static address, the client leases it,
		// and another address with another identifier
		db := storage.NewDatabase(store)
		_, err := db.Lease(ctx, staticIP, booting, time.Hour, false)
		require.NoError(t, err)
		_, err = db.Lease(ctx, otherIP, running, time.Hour, false)
		require.NoError(t, err)

		db = storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: lease.NewClient(identityMAC), IP: staticIP}))

		for _, cli := range []lease.Client{booting, running, lease.NewClient(identityMAC)} {
			require.NoError(t, db.Reserve(ctx, staticIP, cli), cli.ID)
			leaseTime, err := db.Lease(ctx, staticIP, cli, time.Hour, true)
			require.NoError(t, err, cli.ID)
			assert.Equal(t, time.Hour, leaseTime)
			assert.Equal(t, hwID, owner(t, store, staticIP))

			records, err := db.ClientRecords(ctx, cli)
			require.NoError(t, err)
			require.Len(t, records, 2, cli.ID)
			assert.Equal(t, staticIP.String(), records[0].IP.String())
			assert.Equal(t, lease.ClientRecord{IP: staticIP}, records[1])

			assert.NoError(t, db.Release(ctx, staticIP, &cli))
		}

		// the client gave up the other address
		assert.Empty(t, owner(t, store, otherIP))

		// its identifier doesn't make another computer the client
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, stranger), lease.ErrAddressReserved)
		assert.ErrorIs(t, db.Release(ctx, staticIP, &stranger), storage.ErrClientMismatch)

		// once the static reservation is gone, the client keeps the lease
		_, err = db.Lease(ctx, staticIP, running, time.Hour, true)
		require.NoError(t, err)

		renews := func(cli lease.Client) lease.Client {
			cli.RequestedIP = staticIP
			return cli
		}

		db = storage.NewDatabase(store)
		_, err = db.Lease(ctx, staticIP, renews(stranger), time.Hour, true)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)
		_, err = db.Lease(ctx, staticIP, renews(running), time.Hour, true)
		assert.NoError(t, err)
	})
}

// TestStaticConflictOfIdentifiedClient checks that a client that sends a
// client identifier gives up a lease of an address that is now assigned to
// another client when it's refused, also if the lease is stored for its
// hardware address.
func TestStaticConflictOfIdentifiedClient(t *testing.T) {
	ctx := context.Background()
	ip := net.IP{10, 0, 0, 1}
	client := lease.Client{HwAddr: identityMAC, ID: "id:01", RequestedIP: ip}
	staticClient := lease.NewClient(net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})

	for _, id := range []lease.ClientID{client.ID, lease.HardwareAddrID(identityMAC)} {
		forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
			require.NoError(t, store.Create(ctx, ip, id, true, time.Now().Add(time.Hour)))

			db := storage.NewDatabase(store)
			require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: ip}))
			assert.ErrorIs(t, db.Reserve(ctx, ip, staticClient), lease.ErrAddressReserved)

			_, err := db.Lease(ctx, ip, client, time.Hour, true)
			assert.ErrorIs(t, err, lease.ErrAddressReserved)
			assert.NoError(t, db.Reserve(ctx, ip, staticClient))
			assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, client))
		})
	}
}
