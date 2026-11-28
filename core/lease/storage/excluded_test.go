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

// TestExclude checks that no client gets an excluded IP address, and that a
// client that has a lease of it, from before it was excluded, loses the
// lease when it asks for the address again, so that it can get another one.
func TestExclude(t *testing.T) {
	const reason = "it is the address of the server"

	ctx := context.Background()
	excluded := net.IP{10, 0, 0, 1}
	holder := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		require.NoError(t, store.Create(ctx, excluded, lease.HardwareAddrID(holder.HwAddr), true, time.Now().Add(time.Hour)))

		// DHCP messages have addresses in their 4 byte form, while the
		// address of a server is configured in the 16 byte form
		db := storage.NewDatabase(store)
		require.NoError(t, db.Exclude(net.ParseIP("10.0.0.1"), reason))

		// excluding the address again changes nothing
		require.NoError(t, db.Exclude(excluded, "another reason"))

		err := db.Reserve(ctx, excluded, client)
		assert.ErrorIs(t, err, lease.ErrAddressExcluded)
		assert.EqualError(t, err, "IP is not available to clients: "+reason)

		_, err = db.Lease(ctx, excluded, client, time.Hour, false)
		assert.ErrorIs(t, err, lease.ErrAddressExcluded)
		assert.EqualError(t, err, "IP is not available to clients: "+reason)

		// the client that still has the lease may use the address until it
		// asks for it
		owner, leased, _, err := store.FindByIP(ctx, excluded)
		require.NoError(t, err)
		assert.Equal(t, lease.HardwareAddrID(holder.HwAddr), owner)
		assert.True(t, leased)

		// a client has a single lease, so it only gets another address once
		// the one of the excluded address is gone
		assert.Error(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, holder))

		_, err = db.Lease(ctx, excluded, holder, time.Hour, true)
		assert.ErrorIs(t, err, lease.ErrAddressExcluded)

		_, _, _, err = store.FindByIP(ctx, excluded)
		assert.True(t, storage.IsNotFound(err), "unexpected error %v", err)

		_, err = db.Lease(ctx, net.IP{10, 0, 0, 2}, holder, time.Hour, false)
		assert.NoError(t, err)
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 3}, client))

		// nothing is stored for the excluded address
		assert.ErrorIs(t, db.Reserve(ctx, excluded, holder), lease.ErrAddressExcluded)

		ips, err := store.ListIPs(ctx)
		require.NoError(t, err)
		assert.Len(t, ips, 2)
	})
}

// TestExcludeReserved checks that a client that reserved an IP address
// before it was excluded, as it was offered the address, is refused the
// address, and gets another one.
func TestExcludeReserved(t *testing.T) {
	ctx := context.Background()
	excluded := net.IP{10, 0, 0, 1}
	client := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)
		require.NoError(t, db.Reserve(ctx, excluded, client))
		require.NoError(t, db.Exclude(excluded, "it is the address of the server"))

		assert.ErrorIs(t, db.Reserve(ctx, excluded, client), lease.ErrAddressExcluded)
		assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, client))

		// clients are identified by their hardware address
		assert.ErrorIs(t, db.Reserve(ctx, excluded, lease.Client{}), lease.ErrNoHardwareAddress)
	})
}

// TestExcludeReleaseAndDecline checks that the client that has a lease of an
// excluded IP address, from before it was excluded, can release and decline
// it like any other address, and that other clients can't.
func TestExcludeReleaseAndDecline(t *testing.T) {
	ctx := context.Background()
	excluded := net.IP{10, 0, 0, 1}
	holder := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}}
	other := lease.Client{HwAddr: net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02}}

	for name, giveUp := range map[string]func(db *storage.Database, cli lease.Client) error{
		"release": func(db *storage.Database, cli lease.Client) error {
			return db.Release(ctx, excluded, &cli)
		},
		"decline": func(db *storage.Database, cli lease.Client) error {
			return db.Decline(ctx, excluded, cli, time.Now().Add(time.Hour))
		},
	} {
		t.Run(name, func(t *testing.T) {
			forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
				require.NoError(t, store.Create(ctx, excluded, lease.HardwareAddrID(holder.HwAddr), true, time.Now().Add(time.Hour)))

				db := storage.NewDatabase(store)
				require.NoError(t, db.Exclude(excluded, "it is the address of the server"))

				assert.ErrorIs(t, giveUp(db, other), storage.ErrClientMismatch)

				_, _, _, err := store.FindByIP(ctx, excluded)
				require.NoError(t, err)

				require.NoError(t, giveUp(db, holder))

				// Nothing is stored for the address anymore, also not that a
				// declined address isn't leased for a while
				ips, err := store.ListIPs(ctx)
				require.NoError(t, err)
				assert.Empty(t, ips)

				assert.ErrorIs(t, db.Reserve(ctx, excluded, holder), lease.ErrAddressExcluded)
				assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, holder))
			})
		})
	}
}

// TestExcludeStatic checks that an IP address is either excluded or
// statically reserved for a client.
func TestExcludeStatic(t *testing.T) {
	ctx := context.Background()
	client := lease.Client{HwAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}}
	db := storage.NewDatabase(openStorage(t, "memory"))

	require.NoError(t, db.Exclude(net.IP{10, 0, 0, 1}, "it is the address of the server"))

	err := db.ReserveStatic(ctx, lease.ReservedAddress{Client: client, IP: net.ParseIP("10.0.0.1")})
	assert.ErrorIs(t, err, lease.ErrAddressExcluded)
	assert.EqualError(t, err, "IP is not available to clients: it is the address of the server")

	// an excluded address isn't reserved for a client
	reserved, err := db.ReservedAddresses(ctx)
	require.NoError(t, err)
	assert.Empty(t, reserved)

	require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: client, IP: net.IP{10, 0, 0, 2}}))
	assert.EqualError(t, db.Exclude(net.ParseIP("10.0.0.2"), "it is the address of the server"),
		"IP 10.0.0.2 is statically reserved for client aa:bb:cc:dd:ee:ff")

	// the static reservation is kept
	assert.NoError(t, db.Reserve(ctx, net.IP{10, 0, 0, 2}, client))

	err = db.Exclude(net.ParseIP("fd00::1"), "it is the address of the server")
	assert.ErrorIs(t, err, lease.ErrInvalidAddress)
	assert.ErrorContains(t, err, "fd00::1 is not an IPv4 address")
	assert.ErrorIs(t, db.Exclude(nil, "it is the address of the server"), lease.ErrInvalidAddress)
}
