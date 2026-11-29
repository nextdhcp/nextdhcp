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

// TestClientRecords checks that the database returns the lease or the
// reservation that it stores for a client, also if it expired, and the
// static address of the client.
func TestClientRecords(t *testing.T) {
	ctx := context.Background()

	client := lease.NewClient(net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01})
	staticClient := lease.NewClient(net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x02})
	ip, staticIP := net.IP{10, 0, 0, 1}, net.IP{10, 0, 0, 2}

	// record checks a stored record; the bolt driver stores expiration
	// times in whole seconds
	record := func(t *testing.T, r lease.ClientRecord, ip net.IP, leased bool, expires time.Time) {
		t.Helper()

		assert.Equal(t, ip.String(), r.IP.String())
		assert.Equal(t, leased, r.Leased)
		if assert.NotNil(t, r.Expires) {
			assert.WithinDuration(t, expires, *r.Expires, 2*time.Second)
		}
	}

	forEachDriver(t, func(t *testing.T, store storage.LeaseStorage) {
		db := storage.NewDatabase(store)

		records, err := db.ClientRecords(ctx, client)
		require.NoError(t, err)
		assert.Empty(t, records)

		// an address that is offered to the client
		require.NoError(t, db.Reserve(ctx, ip, client))

		records, err = db.ClientRecords(ctx, client)
		require.NoError(t, err)
		require.Len(t, records, 1)
		record(t, records[0], ip, false, time.Now().Add(time.Minute))

		// the lease of the address, also once it expired
		for _, leaseTime := range []time.Duration{time.Hour, -time.Hour} {
			_, err = db.Lease(ctx, ip, client, leaseTime, true)
			require.NoError(t, err)

			records, err = db.ClientRecords(ctx, client)
			require.NoError(t, err)
			require.Len(t, records, 1)
			record(t, records[0], ip, true, time.Now().Add(leaseTime))
		}

		// the static address of a client comes after the lease it has of
		// another address
		_, err = db.Lease(ctx, net.IP{10, 0, 0, 3}, staticClient, time.Hour, true)
		require.NoError(t, err)
		require.NoError(t, db.ReserveStatic(ctx, lease.ReservedAddress{Client: staticClient, IP: net.ParseIP("10.0.0.2")}))

		records, err = db.ClientRecords(ctx, staticClient)
		require.NoError(t, err)
		require.Len(t, records, 2)
		record(t, records[0], net.IP{10, 0, 0, 3}, true, time.Now().Add(time.Hour))
		assert.Equal(t, lease.ClientRecord{IP: staticIP}, records[1])

		// the records of other clients are not the client's
		records, err = db.ClientRecords(ctx, client)
		require.NoError(t, err)
		require.Len(t, records, 1)
		assert.Equal(t, ip.String(), records[0].IP.String())

		// the database has no records of a client without hardware
		// address, which it identifies clients by
		records, err = db.ClientRecords(ctx, lease.Client{})
		require.NoError(t, err)
		assert.Empty(t, records)
	})
}
