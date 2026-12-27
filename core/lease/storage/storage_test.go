package storage_test

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/nextdhcp/nextdhcp/core/lease/storage/drivers"
)

// openStorage opens a storage with driver, and closes it when the test ends.
func openStorage(t *testing.T, driver string) storage.LeaseStorage {
	t.Helper()

	var options map[string][]string
	if driver == "bolt" {
		options = map[string][]string{"file": {filepath.Join(t.TempDir(), "leases.db")}}
	}

	store, err := storage.Open(driver, options)
	require.NoError(t, err)

	if c, ok := store.(io.Closer); ok {
		t.Cleanup(func() { assert.NoError(t, c.Close()) })
	}

	return store
}

// forEachDriver runs test as a subtest for each storage driver, with a new
// storage of that driver.
func forEachDriver(t *testing.T, test func(t *testing.T, store storage.LeaseStorage)) {
	t.Helper()

	for _, driver := range []string{"memory", "bolt"} {
		t.Run(driver, func(t *testing.T) {
			test(t, openStorage(t, driver))
		})
	}
}

func TestReserveStatic(t *testing.T) {
	ctx := context.Background()

	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	// DHCP messages have addresses in their 4 byte form, while static
	// addresses are configured in the 16 byte form net.ParseIP returns
	staticIP := net.IP{10, 0, 0, 1}
	otherIP := net.IP{10, 0, 0, 2}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {

		// before the address is static, another client leases it, and the
		// client it's assigned to leases another one
		db := storage.NewDatabase(store)
		_, err := db.Lease(ctx, staticIP, client1, time.Hour, false)
		require.NoError(t, err)
		_, err = db.Lease(ctx, otherIP, staticClient, time.Hour, false)
		require.NoError(t, err)

		// the database is opened again
		db = storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		// the other client may still use its lease, so neither reserving the
		// address nor removing the conflicts removes it, and the static
		// client doesn't get the address yet
		require.NoError(t, db.RemoveStaticConflicts(ctx))

		owner, _, _, err := store.FindByIP(ctx, staticIP)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client1.HwAddr), owner)

		assert.ErrorIs(t, db.Reserve(ctx, staticIP, staticClient), lease.ErrAddressReserved)

		// other clients can neither renew, lease nor reserve the address
		_, err = db.Lease(ctx, staticIP, client1, time.Hour, true)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)
		_, err = db.Lease(ctx, staticIP, client2, time.Hour, false)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, client2), lease.ErrAddressReserved)

		// the lease of the client whose renewal was refused is removed, so
		// that client can get another address
		_, _, _, err = store.FindByIP(ctx, staticIP)
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 3}, client1))

		// the static client uses its lease of another address until it
		// renews it, so other clients don't get that address before the
		// lease expires
		assert.ErrorIs(t, db.Reserve(ctx, otherIP, client2), lease.ErrAddressReserved)
		_, err = db.Lease(ctx, otherIP, client2, time.Hour, false)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)

		// the static client can lease and reserve its address
		assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))
		leaseTime, err := db.Lease(ctx, staticIP, staticClient, time.Hour, false)
		assert.NoError(t, err)
		assert.Equal(t, time.Hour, leaseTime)

		// static reservations are listed once, without expiration time,
		// and the lease of the static client is stored, in place of its
		// lease of another address, which it gave up
		reserved, err := db.ReservedAddresses(ctx)
		require.NoError(t, err)

		var found []lease.ReservedAddress
		for _, r := range reserved {
			if r.IP.Equal(staticIP) {
				found = append(found, r)
			}
		}
		require.Len(t, found, 1)
		assert.Nil(t, found[0].Expires)
		assert.Equal(t, staticClient.HwAddr.String(), found[0].HwAddr.String())

		leases, err := db.Leases(ctx)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		assert.True(t, leases[0].Address.Equal(staticIP))
		assert.Equal(t, lease.HardwareAddrID(staticClient.HwAddr), leases[0].ID)

		owner, leased, _, err := store.FindByIP(ctx, staticIP)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(staticClient.HwAddr), owner)
		assert.True(t, leased)

		// releasing the address succeeds, and deleting the reservation
		// fails, without removing it
		assert.NoError(t, db.Release(ctx, staticIP, nil))
		assert.ErrorIs(t, db.DeleteReservation(ctx, staticIP, nil), lease.ErrStaticReservation)
		assert.ErrorIs(t, db.DeleteReservation(ctx, staticIP, &staticClient), lease.ErrStaticReservation)
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, client2), lease.ErrAddressReserved)

		// static reservations can be repeated, but not changed
		assert.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: staticIP}))
		assert.Error(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: client2, IP: staticIP}))
		assert.Error(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.IP{10, 0, 0, 4}}))
	})
}

func TestReserveStaticInvalid(t *testing.T) {
	db := storage.NewDatabase(openStorage(t, "memory"))
	ctx := context.Background()

	client := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	err := db.ReserveStatic(ctx, lease.ReservedAddress{Client: client, IP: net.ParseIP("fd00::1")})
	assert.ErrorIs(t, err, lease.ErrInvalidAddress)
	assert.ErrorContains(t, err, "fd00::1 is not an IPv4 address")
	assert.ErrorIs(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: client}), lease.ErrInvalidAddress)

	assert.Error(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: lease.Client{ID: "client"}, IP: net.IP{10, 0, 0, 1}}))

	// static reservations don't expire
	expires := time.Now().Add(time.Hour)
	assert.Error(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: client, IP: net.IP{10, 0, 0, 1}, Expires: &expires}))
}

// TestConcurrentRequests checks that copies of a client's message that are
// served at the same time, for example as two relay agents forward it, all
// succeed, and that an IP address is only given to one of several clients.
func TestConcurrentRequests(t *testing.T) {
	const requests = 8

	ctx := context.Background()

	// concurrently calls f several times at once, and returns how many of
	// the calls succeeded
	concurrently := func(f func(i int) error) int {
		var (
			start     = make(chan struct{})
			wg        sync.WaitGroup
			succeeded atomic.Int32
		)

		for i := range requests {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start

				if f(i) == nil {
					succeeded.Add(1)
				}
			}()
		}

		close(start)
		wg.Wait()

		return int(succeeded.Load())
	}

	client := func(i int) lease.Client {
		return lease.Client{HwAddr: net.HardwareAddr{0, 0, 0, 0, byte(i >> 8), byte(i)}}
	}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		for round := range 20 {
			ip := net.IP{10, 0, 0, byte(round)}
			same := client(1000 + round)

			assert.Equal(t, requests, concurrently(func(int) error {
				return db.Reserve(ctx, ip, same)
			}), "reserve")
			assert.Equal(t, requests, concurrently(func(int) error {
				_, err := db.Lease(ctx, ip, same, time.Hour, false)
				return err
			}), "lease")

			ip = net.IP{10, 0, 1, byte(round)}
			assert.Equal(t, requests, concurrently(func(int) error {
				_, err := db.Lease(ctx, ip, client(2000+round), time.Hour, false)
				return err
			}), "lease without reservation")

			// different clients that ask for the same address
			ip = net.IP{10, 0, 2, byte(round)}
			assert.Equal(t, 1, concurrently(func(i int) error {
				return db.Reserve(ctx, ip, client(3000+requests*round+i))
			}), "different clients")
		}
	})
}

// TestReserveExpiredOfOtherClient checks that an IP address whose reservation
// for another client expired can be reserved again.
func TestReserveExpiredOfOtherClient(t *testing.T) {
	ctx := context.Background()
	ip := net.IP{10, 0, 0, 1}
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, ip, lease.HardwareAddrID(client1.HwAddr), false, time.Now().Add(-time.Minute)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.Reserve(ctx, ip, client2))

		owner, leased, _, err := store.FindByIP(ctx, ip)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client2.HwAddr), owner)
		assert.False(t, leased)

		// the reservation of client2 hasn't expired yet
		assert.ErrorIs(t, db.Reserve(ctx, ip, client1), lease.ErrAddressReserved)
	})
}

// TestReserveExpiredOfClient checks that a client reserves an IP address again
// whose lease or reservation it had expired, so that no other client gets the
// address before the client requests it.
func TestReserveExpiredOfClient(t *testing.T) {
	ctx := context.Background()
	ip := net.IP{10, 0, 0, 1}
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	for name, leased := range map[string]bool{"lease": true, "reservation": false} {
		t.Run(name, func(t *testing.T) {
			forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
				require.NoError(t, store.Create(ctx, ip, lease.HardwareAddrID(client.HwAddr), leased, time.Now().Add(-time.Hour)))

				db := storage.NewDatabase(store)
				require.NoError(t, db.Reserve(ctx, ip, client))

				assert.ErrorIs(t, db.Reserve(ctx, ip, other), lease.ErrAddressReserved)
				_, err := db.Lease(ctx, ip, other, time.Hour, false)
				assert.ErrorIs(t, err, lease.ErrAddressReserved)

				leaseTime, err := db.Lease(ctx, ip, client, time.Hour, false)
				require.NoError(t, err)
				assert.Equal(t, time.Hour, leaseTime)
			})
		})
	}
}

// TestLeaseReservedAddress checks that a client that leases the address it
// reserved gets the full lease time, not what remains of its reservation.
func TestLeaseReservedAddress(t *testing.T) {
	ctx := context.Background()
	ip := net.IP{10, 0, 0, 1}
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		// like the range plugin, which reserves the address it offers and
		// leases it when the client requests it
		require.NoError(t, db.Reserve(ctx, ip, client))
		leaseTime, err := db.Lease(ctx, ip, client, time.Hour, false)
		require.NoError(t, err)
		assert.Equal(t, time.Hour, leaseTime)

		_, leased, expiration, err := store.FindByIP(ctx, ip)
		require.NoError(t, err)
		assert.True(t, leased)
		assert.WithinDuration(t, time.Now().Add(time.Hour), expiration, 5*time.Second)
	})
}

// TestLeaseAlmostExpired checks that a client that keeps its lease gets the
// full lease time if less than a second of the lease remains, as lease times
// are sent in whole seconds, while a client with more time left keeps it.
func TestLeaseAlmostExpired(t *testing.T) {
	ctx := context.Background()
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		// the next whole second, as storages may only store whole seconds
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 1}, lease.HardwareAddrID(client.HwAddr), true, time.Now().Truncate(time.Second).Add(time.Second)))
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 2}, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(10*time.Minute)))

		db := storage.NewDatabase(store)

		leaseTime, err := db.Lease(ctx, net.IP{10, 0, 0, 1}, client, time.Hour, false)
		require.NoError(t, err)
		assert.Equal(t, time.Hour, leaseTime)

		_, _, expiration, err := store.FindByIP(ctx, net.IP{10, 0, 0, 1})
		require.NoError(t, err)
		assert.WithinDuration(t, time.Now().Add(time.Hour), expiration, 5*time.Second)

		leaseTime, err = db.Lease(ctx, net.IP{10, 0, 0, 2}, other, time.Hour, false)
		require.NoError(t, err)
		assert.InDelta(t, 10*time.Minute, leaseTime, float64(5*time.Second))
	})
}

// TestReleaseStaticConflict checks that releasing a statically reserved IP
// address removes a stored lease of it that RemoveStaticConflicts didn't
// remove, for example because it failed, but keeps the static reservation.
func TestReleaseStaticConflict(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		require.NoError(t, db.Release(ctx, staticIP, nil))

		_, _, _, err := store.FindByIP(ctx, staticIP)
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)

		// so the other client can get another address
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, other))
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, other), lease.ErrAddressReserved)

		// releasing it again still succeeds
		assert.NoError(t, db.Release(ctx, staticIP, nil))
	})
}

// TestReserveExpiredKeptForClientWithAddress checks that reserving an IP
// address whose entry of another client expired doesn't remove that entry
// if the client can't get the address anyway, as it has another one.
func TestReserveExpiredKeptForClientWithAddress(t *testing.T) {
	ctx := context.Background()
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 1}, lease.HardwareAddrID(client1.HwAddr), true, time.Now().Add(-time.Minute)))
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 2}, lease.HardwareAddrID(client2.HwAddr), false, time.Now().Add(time.Minute)))

		db := storage.NewDatabase(store)

		var duplicate *storage.ErrDuplicateClientID
		assert.ErrorAs(t, db.Reserve(ctx, net.IP{10, 0, 0, 1}, client2), &duplicate)

		owner, _, _, err := store.FindByIP(ctx, net.IP{10, 0, 0, 1})
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client1.HwAddr), owner)
	})
}

// TestLeaseExpiredKeptForClientWithAddress checks that leasing an IP address
// whose entry of another client expired doesn't remove that entry if the
// client can't get the address anyway, as it has another one.
func TestLeaseExpiredKeptForClientWithAddress(t *testing.T) {
	ctx := context.Background()
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 1}, lease.HardwareAddrID(client1.HwAddr), true, time.Now().Add(-time.Minute)))
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 2}, lease.HardwareAddrID(client2.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)

		var duplicate *storage.ErrDuplicateClientID
		_, err := db.Lease(ctx, net.IP{10, 0, 0, 1}, client2, time.Hour, false)
		assert.ErrorAs(t, err, &duplicate)

		owner, _, _, err := store.FindByIP(ctx, net.IP{10, 0, 0, 1})
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client1.HwAddr), owner)
	})
}

// TestStaticConflictHealed checks that when another client asks for a
// statically reserved IP address, its stored lease of the address that
// RemoveStaticConflicts didn't remove, for example because it failed, is
// removed, so that the client can get another address.
func TestStaticConflictHealed(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		// the other client tries to renew its lease
		_, err := db.Lease(ctx, staticIP, other, time.Hour, true)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)

		_, _, _, err = store.FindByIP(ctx, staticIP)
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)

		// so it can get another address
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, other))
	})
}

// TestStaticConflictKeepsOwnerLease checks that removing the conflicts with a
// static reservation and releasing the address keep a stored lease of the
// address for the client it's reserved for.
func TestStaticConflictKeepsOwnerLease(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(staticClient.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		require.NoError(t, db.RemoveStaticConflicts(ctx))
		require.NoError(t, db.Release(ctx, staticIP, nil))

		owner, leased, _, err := store.FindByIP(ctx, staticIP)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(staticClient.HwAddr), owner)
		assert.True(t, leased)
	})
}

// TestLeaseStatic checks that the lease of a statically reserved IP address
// for its client is stored, in place of the client's lease of another
// address, which it gave up, and of another client's lease of the address.
func TestLeaseStatic(t *testing.T) {
	ctx := context.Background()
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		// another client's lease of the address expired
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 1}, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(-time.Minute)))
		require.NoError(t, store.Create(ctx, net.IP{10, 0, 0, 2}, lease.HardwareAddrID(staticClient.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		// the static plugin has addresses in the 16 byte form
		leaseTime, err := db.Lease(ctx, net.ParseIP("10.0.0.1"), staticClient, time.Hour, true)
		require.NoError(t, err)
		assert.Equal(t, time.Hour, leaseTime)

		// storages and DHCP messages have them in the 4 byte form
		owner, leased, expiration, err := store.FindByIP(ctx, net.IP{10, 0, 0, 1})
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(staticClient.HwAddr), owner)
		assert.True(t, leased)
		assert.WithinDuration(t, time.Now().Add(time.Hour), expiration, 5*time.Second)

		_, _, _, err = store.FindByIP(ctx, net.IP{10, 0, 0, 2})
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)

		leases, err := db.Leases(ctx)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		assert.True(t, leases[0].Address.Equal(net.IP{10, 0, 0, 1}))

		// renewing it extends it
		leaseTime, err = db.Lease(ctx, net.IP{10, 0, 0, 1}, staticClient, 2*time.Hour, true)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Hour, leaseTime)

		_, _, expiration, err = store.FindByIP(ctx, net.IP{10, 0, 0, 1})
		require.NoError(t, err)
		assert.WithinDuration(t, time.Now().Add(2*time.Hour), expiration, 5*time.Second)
	})
}

// TestStaticAddressInUse checks that a statically reserved IP address isn't
// leased to its client while another client has a lease of it that hasn't
// expired, from before the address was reserved, which that client may still
// use, until that client asks for an address.
func TestStaticAddressInUse(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(client1.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))
		require.NoError(t, db.RemoveStaticConflicts(ctx))

		inUse := func() {
			t.Helper()

			owner, _, _, err := store.FindByIP(ctx, staticIP)
			require.NoError(t, err)
			assert.Equal(t, lease.HardwareAddrID(client1.HwAddr), owner)
		}

		// the static client doesn't get the address
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, staticClient), lease.ErrAddressReserved)
		_, err := db.Lease(ctx, staticIP, staticClient, time.Hour, true)
		assert.ErrorIs(t, err, lease.ErrAddressReserved)
		inUse()

		// a third client asking for it doesn't end the lease
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, client2), lease.ErrAddressReserved)
		inUse()

		// the client asking for it does, so the static client gets it
		assert.ErrorIs(t, db.Reserve(ctx, staticIP, client1), lease.ErrAddressReserved)
		assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))
		leaseTime, err := db.Lease(ctx, staticIP, staticClient, time.Hour, true)
		assert.NoError(t, err)
		assert.Equal(t, time.Hour, leaseTime)
	})
}

// TestStaticAddressReservedForAnother checks that removing the conflicts with
// a static reservation removes another client's reservation of the address,
// which it doesn't use.
func TestStaticAddressReservedForAnother(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(other.HwAddr), false, time.Now().Add(time.Minute)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))
		require.NoError(t, db.RemoveStaticConflicts(ctx))

		_, _, _, err := store.FindByIP(ctx, staticIP)
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)
		assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))
	})
}

// TestReleaseOfClient checks that releasing an IP address for a client only
// releases the client's own lease or reservation of it.
func TestReleaseOfClient(t *testing.T) {
	ctx := context.Background()
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}
	leasedIP := net.IP{10, 0, 0, 1}
	reservedIP := net.IP{10, 0, 0, 2}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		_, err := db.Lease(ctx, leasedIP, client1, time.Hour, false)
		require.NoError(t, err)
		require.NoError(t, db.Reserve(ctx, reservedIP, client2))

		owner := func(ip net.IP) lease.ClientID {
			t.Helper()

			id, _, _, err := store.FindByIP(ctx, ip)
			if storage.IsNotFound(err) {
				return ""
			}
			require.NoError(t, err)

			return id
		}

		// other clients, and clients without hardware address, whose
		// client ID is empty, don't release them
		assert.ErrorIs(t, db.Release(ctx, leasedIP, &client2), storage.ErrClientMismatch)
		assert.ErrorIs(t, db.Release(ctx, leasedIP, &lease.Client{}), lease.ErrNoHardwareAddress)
		assert.ErrorIs(t, db.Release(ctx, reservedIP, &client1), storage.ErrClientMismatch)
		assert.Equal(t, lease.HardwareAddrID(client1.HwAddr), owner(leasedIP))
		assert.Equal(t, lease.HardwareAddrID(client2.HwAddr), owner(reservedIP))

		// their own clients do, so other clients can get them
		assert.NoError(t, db.Release(ctx, leasedIP, &client1))
		assert.NoError(t, db.Release(ctx, reservedIP, &client2))

		leases, err := db.Leases(ctx)
		require.NoError(t, err)
		assert.Empty(t, leases)

		_, err = db.Lease(ctx, leasedIP, client2, time.Hour, false)
		require.NoError(t, err)
		_, err = db.Lease(ctx, reservedIP, client1, time.Hour, false)
		require.NoError(t, err)

		// and without a client, any lease is released
		assert.NoError(t, db.Release(ctx, leasedIP, nil))
		assert.Empty(t, owner(leasedIP))
	})
}

// TestReleaseKeepsRecord checks that the database keeps a record of the
// address that a client released, as the server should (RFC 2131, section
// 4.3.4), so that the client can get the same address again, until another
// client gets the address or the client gets another one.
func TestReleaseKeepsRecord(t *testing.T) {
	ctx := context.Background()
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}
	ip, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}

	for name, tc := range map[string]struct {
		get    func(db *storage.Database) error
		record string // the address on record for the client afterwards
	}{
		"nothing":         {func(*storage.Database) error { return nil }, "10.0.0.1"},
		"reserved again":  {func(db *storage.Database) error { return db.Reserve(ctx, ip, client) }, "10.0.0.1"},
		"another address": {func(db *storage.Database) error { return db.Reserve(ctx, otherIP, client) }, "10.0.0.2"},
		"another client":  {func(db *storage.Database) error { return db.Reserve(ctx, ip, other) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
				db := storage.NewDatabase(store)
				_, err := db.Lease(ctx, ip, client, time.Hour, false)
				require.NoError(t, err)
				require.NoError(t, db.Release(ctx, ip, &client))

				records, err := db.ClientRecords(ctx, client)
				require.NoError(t, err)
				require.Len(t, records, 1)
				assert.Equal(t, ip.String(), records[0].IP.String())
				assert.False(t, records[0].Leased)
				assert.False(t, time.Now().Before(*records[0].Expires), "the address is still reserved")

				require.NoError(t, tc.get(db))

				records, err = db.ClientRecords(ctx, client)
				require.NoError(t, err)
				if tc.record == "" {
					assert.Empty(t, records)
				} else if assert.Len(t, records, 1) {
					assert.Equal(t, tc.record, records[0].IP.String())
				}
			})
		})
	}
}

// TestExpiredLeaseOfAnotherAddress checks that a client whose lease expired
// can get another address, instead of being kept from it by the lease.
func TestExpiredLeaseOfAnotherAddress(t *testing.T) {
	ctx := context.Background()
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}
	ip, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}

	for name, get := range map[string]func(db *storage.Database) error{
		"reserve": func(db *storage.Database) error { return db.Reserve(ctx, otherIP, client) },
		"lease": func(db *storage.Database) error {
			_, err := db.Lease(ctx, otherIP, client, time.Hour, false)
			return err
		},
	} {
		for otherName, expired := range map[string]bool{"free address": false, "address of an expired lease": true} {
			t.Run(name+"/"+otherName, func(t *testing.T) {
				forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
					require.NoError(t, store.Create(ctx, ip, lease.HardwareAddrID(client.HwAddr), true, time.Now().Add(-time.Hour)))
					if expired {
						require.NoError(t, store.Create(ctx, otherIP, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(-time.Hour)))
					}

					db := storage.NewDatabase(store)
					require.NoError(t, get(db))
					assert.Equal(t, lease.HardwareAddrID(client.HwAddr), owner(t, store, otherIP))
					assert.Empty(t, owner(t, store, ip))
				})
			})
		}
	}
}

// TestReleaseStaticOfClient checks that releasing a statically reserved IP
// address for a client only releases the client's own lease or reservation
// of it, and keeps the lease of the client the address is reserved for.
func TestReleaseStaticOfClient(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	third := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		// another client leased the address before it was reserved
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		owner := func() lease.ClientID {
			t.Helper()

			id, _, _, err := store.FindByIP(ctx, staticIP)
			if storage.IsNotFound(err) {
				return ""
			}
			require.NoError(t, err)

			return id
		}

		// neither the client the address is reserved for nor any other
		// client releases that lease
		for _, cli := range []lease.Client{staticClient, third} {
			assert.ErrorIs(t, db.Release(ctx, staticIP, &cli), storage.ErrClientMismatch)
		}
		assert.ErrorIs(t, db.Release(ctx, staticIP, &lease.Client{}), lease.ErrNoHardwareAddress)
		assert.Equal(t, lease.HardwareAddrID(other.HwAddr), owner())

		// its own client does
		require.NoError(t, db.Release(ctx, staticIP, &other))
		assert.Empty(t, owner())

		// once the address is leased to the client it's reserved for, other
		// clients can't release it, while that client ends its lease, but
		// not its static reservation
		_, err := db.Lease(ctx, staticIP, staticClient, time.Hour, true)
		require.NoError(t, err)

		assert.ErrorIs(t, db.Release(ctx, staticIP, &other), storage.ErrClientMismatch)
		assert.NoError(t, db.Release(ctx, staticIP, &staticClient))
		assert.Equal(t, lease.HardwareAddrID(staticClient.HwAddr), owner())

		leases, err := db.Leases(ctx)
		require.NoError(t, err)
		assert.Empty(t, leases)

		assert.ErrorIs(t, db.Reserve(ctx, staticIP, other), lease.ErrAddressReserved)
		assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))
	})
}

// TestStaticRefusalWithoutHardwareAddress checks that a client without
// hardware address, whose client ID is empty, is refused a statically
// reserved IP address without removing the lease that another client, or the
// client the address is reserved for, holds: storages delete any client's
// entry for an empty client ID.
func TestStaticRefusalWithoutHardwareAddress(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	for name, holder := range map[string]lease.Client{
		"lease of another client": other,
		"lease of its client":     staticClient,
	} {
		t.Run(name, func(t *testing.T) {
			forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
				require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(holder.HwAddr), true, time.Now().Add(time.Hour)))

				db := storage.NewDatabase(store)
				require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

				noHwAddr := lease.Client{}
				assert.ErrorIs(t, db.Reserve(ctx, staticIP, noHwAddr), lease.ErrNoHardwareAddress)
				_, err := db.Lease(ctx, staticIP, noHwAddr, time.Hour, false)
				assert.ErrorIs(t, err, lease.ErrNoHardwareAddress)

				id, leased, _, err := store.FindByIP(ctx, staticIP)
				require.NoError(t, err)
				assert.Equal(t, lease.HardwareAddrID(holder.HwAddr), id)
				assert.True(t, leased)
			})
		})
	}
}

// TestClientWithoutHardwareAddress checks that the database refuses clients
// without hardware address, which it identifies clients by: they would all
// share one lease, and could remove the entries of other clients.
func TestClientWithoutHardwareAddress(t *testing.T) {
	ctx := context.Background()
	ip := net.IP{10, 0, 0, 1}
	noHwAddr := lease.Client{Hostname: "unknown"}
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		assert.ErrorIs(t, db.Reserve(ctx, ip, noHwAddr), lease.ErrNoHardwareAddress)
		_, err := db.Lease(ctx, ip, noHwAddr, time.Hour, false)
		assert.ErrorIs(t, err, lease.ErrNoHardwareAddress)

		ips, err := store.ListIPs(ctx)
		require.NoError(t, err)
		assert.Empty(t, ips)

		// nor does it release or delete the entries of other clients for it
		_, err = db.Lease(ctx, ip, client, time.Hour, false)
		require.NoError(t, err)
		assert.ErrorIs(t, db.Release(ctx, ip, &noHwAddr), lease.ErrNoHardwareAddress)
		assert.ErrorIs(t, db.DeleteReservation(ctx, ip, &noHwAddr), lease.ErrNoHardwareAddress)

		owner, leased, _, err := store.FindByIP(ctx, ip)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client.HwAddr), owner)
		assert.True(t, leased)
	})
}

// TestDecline checks that an IP address that its client declined isn't leased
// or reserved to any client until the given time, and that only that client
// can decline it.
func TestDecline(t *testing.T) {
	ctx := context.Background()
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}
	leasedIP := net.IP{10, 0, 0, 1}
	reservedIP := net.IP{10, 0, 0, 2}
	until := time.Now().Add(time.Hour)

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		_, err := db.Lease(ctx, leasedIP, client1, time.Hour, false)
		require.NoError(t, err)
		require.NoError(t, db.Reserve(ctx, reservedIP, client2))

		// other clients can't decline an address
		assert.ErrorIs(t, db.Decline(ctx, leasedIP, client2, until), storage.ErrClientMismatch)
		assert.ErrorIs(t, db.Decline(ctx, leasedIP, lease.Client{}, until), lease.ErrNoHardwareAddress)
		err = db.Decline(ctx, net.IP{10, 0, 0, 3}, client1, until)
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)

		owner, _, _, err := store.FindByIP(ctx, leasedIP)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client1.HwAddr), owner)

		// the clients decline their addresses, one after the other
		require.NoError(t, db.Decline(ctx, leasedIP, client1, until))
		require.NoError(t, db.Decline(ctx, reservedIP, client2, until))

		// so no client gets them, not even the clients that declined them,
		// whose leases and reservations are removed
		for _, ip := range []net.IP{leasedIP, reservedIP} {
			for _, cli := range []lease.Client{client1, client2} {
				assert.ErrorIs(t, db.Reserve(ctx, ip, cli), lease.ErrAddressReserved)
				_, err := db.Lease(ctx, ip, cli, time.Hour, false)
				assert.ErrorIs(t, err, lease.ErrAddressReserved)
			}
		}

		leases, err := db.Leases(ctx)
		require.NoError(t, err)
		assert.Empty(t, leases)

		// and they get other addresses
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 3}, client1))
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 4}, client2))
	})
}

// TestDeclineRenewed checks that a client that renews its lease of a declined
// IP address gets it: it's the device that uses the address, whose lease the
// database doesn't know. No other client gets it, before or after that.
func TestDeclineRenewed(t *testing.T) {
	ctx := context.Background()
	ip, otherIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}
	client := func(i byte) lease.Client {
		return lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, i}}
	}
	declines, user, stranger, busy := client(1), client(2), client(3), client(4)

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)
		_, err := db.Lease(ctx, otherIP, busy, time.Hour, false)
		require.NoError(t, err)
		require.NoError(t, db.Reserve(ctx, ip, declines))
		require.NoError(t, db.Decline(ctx, ip, declines, time.Now().Add(time.Hour)))

		refused := func(cli lease.Client, renew bool) {
			t.Helper()

			assert.ErrorIs(t, db.Reserve(ctx, ip, cli), lease.ErrAddressReserved)
			_, err := db.Lease(ctx, ip, cli, time.Hour, renew)
			assert.ErrorIs(t, err, lease.ErrAddressReserved)
		}

		// a client that doesn't have the address yet
		refused(user, false)

		// a client that has a lease of another address doesn't use this one,
		// and the address stays declined
		_, err = db.Lease(ctx, ip, busy, time.Hour, true)
		assert.Error(t, err)
		refused(stranger, false)

		leaseTime, err := db.Lease(ctx, ip, user, 2*time.Hour, true)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Hour, leaseTime)
		assert.Equal(t, lease.HardwareAddrID(user.HwAddr), owner(t, store, ip))

		// now it's a lease like any other
		refused(stranger, true)
		_, err = db.Lease(ctx, ip, user, time.Hour, true)
		assert.NoError(t, err)
	})
}

// TestDeclineExpires checks that a declined IP address is leased again once
// the given time passed.
func TestDeclineExpires(t *testing.T) {
	ctx := context.Background()
	ip := net.IP{10, 0, 0, 1}
	client1 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client2 := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		_, err := db.Lease(ctx, ip, client1, time.Hour, false)
		require.NoError(t, err)
		require.NoError(t, db.Decline(ctx, ip, client1, time.Now().Add(-time.Minute)))

		leaseTime, err := db.Lease(ctx, ip, client2, time.Hour, false)
		require.NoError(t, err)
		assert.Equal(t, time.Hour, leaseTime)

		owner, leased, _, err := store.FindByIP(ctx, ip)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(client2.HwAddr), owner)
		assert.True(t, leased)
	})
}

// TestDeclineStatic checks that another client that still has a lease of a
// static IP address declines it without keeping it from the client it's
// reserved for, and that this client doesn't get the address either after it
// declined it, as another device uses it, until the given time.
func TestDeclineStatic(t *testing.T) {
	ctx := context.Background()
	staticIP := net.IP{10, 0, 0, 1}
	staticClient := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}, ID: "id:01"}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	third := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}
	until := time.Now().Add(time.Hour)

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		// another client leased the address before it was reserved
		require.NoError(t, store.Create(ctx, staticIP, lease.HardwareAddrID(other.HwAddr), true, time.Now().Add(time.Hour)))

		db := storage.NewDatabase(store)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))

		// so nobody else has it to decline
		assert.ErrorIs(t, db.Decline(ctx, staticIP, staticClient, until), storage.ErrClientMismatch)
		assert.ErrorIs(t, db.Decline(ctx, staticIP, third, until), storage.ErrClientMismatch)
		assert.Equal(t, lease.HardwareAddrID(other.HwAddr), owner(t, store, staticIP))

		require.NoError(t, db.Decline(ctx, staticIP, other, until))
		assert.Empty(t, owner(t, store, staticIP))
		assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))

		// the client it's reserved for declines it when it's offered the
		// address, and when it leased it
		declined := func() {
			t.Helper()

			require.NoError(t, db.Decline(ctx, staticIP, staticClient, until))

			// also after NextDHCP restarted
			db = storage.NewDatabase(store)
			require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.1")}))
			require.NoError(t, db.RemoveStaticConflicts(ctx))

			for _, cli := range []lease.Client{staticClient, other} {
				assert.ErrorIs(t, db.Reserve(ctx, staticIP, cli), lease.ErrAddressReserved)
				_, err := db.Lease(ctx, staticIP, cli, time.Hour, true)
				assert.ErrorIs(t, err, lease.ErrAddressReserved)
			}

			// the client gets another address meanwhile
			assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, staticClient))

			// a server that finds that no device uses the address anymore
			// releases it
			require.NoError(t, db.Release(ctx, staticIP, nil))
			assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))
		}
		declined()

		_, err := db.Lease(ctx, staticIP, staticClient, time.Hour, true)
		require.NoError(t, err)
		declined()

		// the client gets the address again once the time passed
		require.NoError(t, db.Decline(ctx, staticIP, staticClient, time.Now().Add(-time.Minute)))
		assert.NoError(t, db.Reserve(ctx, staticIP, staticClient))
	})
}
