package dhcpserver

import (
	"hash/fnv"
	"math"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// DefaultLeaseTime is the lease time that handlers which assign addresses
// give clients if none is configured: a DHCPOFFER and the DHCPACK that
// answers a DHCPREQUEST must have one (RFC 2131, table 3).
const DefaultLeaseTime = time.Hour

// leaseTimeOptions are the lease time parameters, which a DHCPACK that
// answers a DHCPINFORM must not have (RFC 2131, section 3.4 and table 3).
var leaseTimeOptions = []dhcpv4.OptionCode{
	dhcpv4.OptionIPAddressLeaseTime,
	dhcpv4.OptionRenewTimeValue,
	dhcpv4.OptionRebindingTimeValue,
}

// randomOf returns a random number for the exchange of messages with a client
// that resp is part of. It's made of the transaction ID, which clients choose
// at random, so that it's the same for the DHCPOFFER and the DHCPACK, which
// should not conflict (RFC 2131, section 3.1), and of the hardware address of
// the client, as some clients always use the same transaction ID.
func randomOf(resp *dhcpv4.DHCPv4) int64 {
	h := fnv.New32a()
	_, _ = h.Write(resp.TransactionID[:])
	_, _ = h.Write(resp.ClientHWAddr)

	return int64(h.Sum32())
}

// setRenewalTimes sets the times in resp, a response with a lease time, after
// which the client asks the server to extend its lease (T1), and then any
// server (T2). A server should return them, adjusted to the time that remains
// of the lease (RFC 2131, section 4.4.5). They are the ones that a handler
// set, as they are configured, if they are earlier than the end of the lease,
// and T1 is earlier than T2. If only one of them is configured, the other one
// is moved if its default isn't on the right side of it, so that the
// configured one is used. Otherwise, they are a half and seven eighths of the
// lease time, which the RFC has as defaults, with some random fuzz around
// them, so that clients that got their leases at the same time, for example
// after a power failure, don't all renew them at the same time.
func setRenewalTimes(resp *dhcpv4.DHCPv4) {
	seconds := func(d time.Duration) int64 { return int64(d / time.Second) }

	lease := seconds(resp.IPAddressLeaseTime(0))
	fuzz := randomOf(resp)%(2*(lease/32)+1) - lease/32
	defaultT1, defaultT2 := lease/2+fuzz, lease*7/8+fuzz

	valid := func(t1, t2 int64) bool { return 0 < t1 && t1 < t2 && t2 < lease }

	t1 := seconds(resp.IPAddressRenewalTime(time.Duration(defaultT1) * time.Second))
	t2 := seconds(resp.IPAddressRebindingTime(time.Duration(defaultT2) * time.Second))

	switch hasT1, hasT2 := resp.Options.Has(dhcpv4.OptionRenewTimeValue), resp.Options.Has(dhcpv4.OptionRebindingTimeValue); {
	case hasT1 && !hasT2 && t1 >= t2:
		// like the default, where T2 is three quarters of the way from T1
		// to the end of the lease
		t2 = t1 + (lease-t1)*3/4
	case hasT2 && !hasT1 && t1 >= t2:
		// and T1 is four sevenths of T2
		t1 = t2 * 4 / 7
	}

	if !valid(t1, t2) {
		t1, t2 = defaultT1, defaultT2
	}

	// a lease that never expires isn't renewed, and one of less than three
	// seconds is too short to have times between its start and its end
	if lease == math.MaxUint32 || !valid(t1, t2) {
		resp.Options.Del(dhcpv4.OptionRenewTimeValue)
		resp.Options.Del(dhcpv4.OptionRebindingTimeValue)

		return
	}

	resp.UpdateOption(dhcpv4.OptRenewTimeValue(time.Duration(t1) * time.Second))
	resp.UpdateOption(dhcpv4.OptRebindingTimeValue(time.Duration(t2) * time.Second))
}
