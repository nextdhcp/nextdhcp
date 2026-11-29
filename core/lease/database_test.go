package lease

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDatabaseContextKeys(t *testing.T) {
	ctx := context.Background()

	// invalid types should panic
	ctx = context.WithValue(ctx, Key{}, "invalid-type")
	assert.Panics(t, func() {
		GetDatabase(ctx)
	})

	db := Database(nil)
	ctx = WithDatabase(ctx, db)
	assert.Equal(t, db, GetDatabase(ctx))
}

// TestClientRecordCurrent checks which records tell the address that a
// client has now: its static address, or a lease that hasn't expired, but
// not an address that was only offered to it, or a lease that expired.
func TestClientRecordCurrent(t *testing.T) {
	now := time.Now()
	later, earlier := now.Add(time.Minute), now.Add(-time.Minute)
	ip := net.IP{10, 0, 0, 1}

	for name, tc := range map[string]struct {
		record  ClientRecord
		current bool
	}{
		"static address":           {record: ClientRecord{IP: ip}, current: true},
		"lease":                    {record: ClientRecord{IP: ip, Leased: true, Expires: &later}, current: true},
		"lease that expired":       {record: ClientRecord{IP: ip, Leased: true, Expires: &earlier}},
		"lease that expires now":   {record: ClientRecord{IP: ip, Leased: true, Expires: &now}},
		"reservation":              {record: ClientRecord{IP: ip, Expires: &later}},
		"reservation that expired": {record: ClientRecord{IP: ip, Expires: &earlier}},
	} {
		assert.Equal(t, tc.current, tc.record.Current(now), name)
	}
}
