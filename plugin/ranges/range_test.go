package ranges

import (
	"context"
	"net"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/nextdhcp/nextdhcp/core/lease/iprange"
	"github.com/nextdhcp/nextdhcp/core/lease/mockdb"
	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestRangeValidation checks that ranges must be of IPv4 addresses and must
// not start after their end, in the Dhcpfile and in the JSON config.
func TestRangeValidation(t *testing.T) {
	for _, input := range []string{
		"range 127.0.0.10 127.0.0.20",
		"range 127.0.0.10 127.0.0.10",
	} {
		p := new(RangePlugin)
		require.NoError(t, p.UnmarshalCaddyfile(caddyfile.NewTestDispenser(input)), input)

		_, err := test.Provision(t, p)
		assert.NoError(t, err, input)
	}

	for _, input := range []string{
		"range fd00::10 fd00::20",
		"range 10.0.0.10 fd00::20",
		"range 10.0.0.20 10.0.0.10",
	} {
		err := new(RangePlugin).UnmarshalCaddyfile(caddyfile.NewTestDispenser(input))
		assert.ErrorContains(t, err, "Testfile:1", input)
	}

	for _, r := range []*iprange.IPRange{
		{Start: net.ParseIP("fd00::10"), End: net.ParseIP("fd00::20")},
		{Start: net.IP{10, 0, 0, 20}, End: net.IP{10, 0, 0, 10}},
		nil,
	} {
		_, err := test.Provision(t, &RangePlugin{Ranges: iprange.IPRanges{r}})
		assert.Error(t, err, "%v", r)
	}
}

// TestRangeOutsideSubnet checks that a range must be part of the subnet that
// the server serves: a client can't use another address, as it gets the subnet
// mask of the server and reaches neither the server nor its router with it.
func TestRangeOutsideSubnet(t *testing.T) {
	for _, tc := range []struct{ start, end string }{
		{"10.0.0.10", "10.0.0.20"},
		{"126.255.255.250", "127.0.0.20"},
		{"127.0.0.10", "128.0.0.10"},
	} {
		// after a valid one, like in the server block of the subnet
		p := &RangePlugin{Ranges: iprange.IPRanges{
			{Start: net.IP{127, 0, 0, 100}, End: net.IP{127, 0, 0, 200}},
			{Start: net.ParseIP(tc.start), End: net.ParseIP(tc.end)},
		}}

		_, err := test.Provision(t, p)
		assert.ErrorContains(t, err, "IP range "+tc.start+"-"+tc.end+" is not part of the subnet 127.0.0.0/8 of the server")
	}
}

// TestFindUnboundAddrWithoutHardwareAddress checks that the plugin stops
// looking for an address for a client without client identifier and hardware
// address once the database refuses the client, instead of trying each
// address of its ranges.
func TestFindUnboundAddrWithoutHardwareAddress(t *testing.T) {
	p := &RangePlugin{
		Ranges: iprange.IPRanges{{Start: net.IP{10, 0, 0, 1}, End: net.IP{10, 0, 0, 100}}},
	}

	for _, requested := range []net.IP{nil, {10, 0, 0, 5}} {
		db := new(mockdb.MockDatabase)
		db.On("Reserve", mock.Anything, mock.Anything).Return(lease.ErrNoHardwareAddress)
		db.On("ClientRecords", mock.Anything).Return(nil, nil)
		db.On("Leases").Return([]lease.Lease(nil), nil)
		db.On("ReservedAddresses").Return([]lease.ReservedAddress(nil), nil)

		_, err := p.findUnboundAddr(context.Background(), lease.Client{}, requested, db)
		assert.ErrorIs(t, err, lease.ErrNoHardwareAddress)
		db.AssertNumberOfCalls(t, "Reserve", 1)
	}
}
