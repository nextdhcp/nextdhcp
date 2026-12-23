package iface

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestByIP(t *testing.T) {
	iface, err := ByIP(net.IP{127, 0, 0, 1})
	assert.NoError(t, err)
	assert.Equal(t, "lo", iface.Name)

	iface, err = ByIP(net.IP{127, 0, 1, 1})
	assert.Error(t, err)
	assert.Nil(t, iface)
}

func TestContains(t *testing.T) {
	iface, inet, err := Contains(net.IP{127, 0, 0, 1})
	assert.NoError(t, err)
	assert.Equal(t, "lo", iface.Name)
	assert.NotNil(t, inet)
	assert.Equal(t, "127.0.0.1/8", inet.String())

	iface, inet, err = Contains(net.IP{127, 0, 1, 1})
	assert.NoError(t, err)
	assert.Equal(t, "lo", iface.Name)
	assert.NotNil(t, inet)
	assert.Equal(t, "127.0.0.1/8", inet.String())

	iface, inet, err = Contains(net.IP{1, 2, 3, 4})
	assert.Error(t, err)
	assert.Nil(t, iface)
	assert.Nil(t, inet)
}

// TestMostSpecific checks that the network with the longest prefix is found
// if the networks of several interfaces contain an address, like IP routing
// does, whatever their order.
func TestMostSpecific(t *testing.T) {
	network := func(name, cidr string) attachedNetwork {
		ip, ipNet, err := net.ParseCIDR(cidr)
		require.NoError(t, err)

		// like the address of an interface
		ipNet.IP = ip

		return attachedNetwork{&net.Interface{Name: name}, ipNet}
	}

	networks := []attachedNetwork{
		network("eth0", "10.0.0.5/8"),
		network("vboxnet1", "10.100.0.1/24"),
		network("eth1", "10.100.3.1/16"),
		network("eth2", "fd00::1/64"),
	}

	for ip, expected := range map[string]string{
		"10.100.0.150": "vboxnet1 10.100.0.1/24",
		"10.100.1.150": "eth1 10.100.3.1/16",
		"10.1.0.150":   "eth0 10.0.0.5/8",
		"fd00::150":    "eth2 fd00::1/64",
	} {
		for range networks {
			networks = append(networks[1:], networks[0])

			found, ok := mostSpecific(net.ParseIP(ip), networks)
			if assert.True(t, ok, ip) {
				assert.Equal(t, expected, found.iface.Name+" "+found.ipNet.String(), ip)
			}
		}
	}

	_, ok := mostSpecific(net.ParseIP("192.168.0.1"), networks)
	assert.False(t, ok)

	_, ok = mostSpecific(nil, networks)
	assert.False(t, ok)
}

func TestContainsOn(t *testing.T) {
	inet, err := ContainsOn("lo", net.IP{127, 0, 1, 1})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1/8", inet.String())

	_, err = ContainsOn("lo", net.IP{1, 2, 3, 4})
	assert.EqualError(t, err, "interface lo has no network with 1.2.3.4")

	_, err = ContainsOn("notAnInterface", net.IP{127, 0, 1, 1})
	assert.Error(t, err)
}

func TestByNameOrCIDR(t *testing.T) {
	ip, inet, err := ByNameOrCIDR("lo")
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", ip.String())
	assert.Equal(t, "127.0.0.1/8", inet.String())

	ip, inet, err = ByNameOrCIDR("127.0.0.1/8")
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", ip.String())
	assert.Equal(t, "127.0.0.0/8", inet.String())

	_, _, err = ByNameOrCIDR("notAnIpOrInterface")
	require.Error(t, err)
}

func TestIPv4(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	require.NoError(t, err)

	ip, err := IPv4(lo)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", ip.String())

	_, err = IPv4(&net.Interface{Index: 1 << 30, Name: "none"})
	assert.Error(t, err)
}
