package dhcpserver

import (
	"fmt"
	"net"

	"github.com/nextdhcp/nextdhcp/core/lease/storage"
)

// DatabaseConfig selects and configures the lease database of a server.
type DatabaseConfig struct {
	// Driver is the name of the storage driver, for example "bolt" or
	// "memory".
	Driver string `json:"driver,omitempty"`

	// Options are passed to the driver. The arguments that follow the
	// driver name in the Dhcpfile are stored under the key "__args__".
	Options map[string][]string `json:"options,omitempty"`
}

func (s *Server) openDatabase() error {
	// each subnet has a file of its own. If this host isn't on the subnet, the
	// address of the server is the one of another subnet, and a smaller subnet
	// that is served too may have the same network address
	name := s.IP.String()
	if s.relayed {
		ones, _ := s.Network.Mask.Size()
		name = fmt.Sprintf("%s-%d", s.Network.IP, ones)
	}

	driver := "bolt"
	options := map[string][]string{
		"file": {name + ".db"},
	}

	if s.DatabaseConfig != nil {
		driver = s.DatabaseConfig.Driver
		options = s.DatabaseConfig.Options
	}

	store, err := storage.Open(driver, options)
	if err != nil {
		return err
	}

	db := storage.NewDatabase(store)
	db.SetLogger(s.logger)

	s.store = store
	s.Database = db

	return s.excludeAddresses(db)
}

// excludeAddresses keeps the addresses of the subnet that no client can have
// from the clients of db: a server only offers and leases addresses that are
// available (RFC 2131, sections 3.1 and 4.3.1).
func (s *Server) excludeAddresses(db *storage.Database) error {
	// the server uses its own address itself
	if err := db.Exclude(s.IP, "it is the address of the server"); err != nil {
		return err
	}

	network, broadcast, ok := subnetAddresses(s.Network)
	if !ok {
		return nil
	}

	if err := db.Exclude(network, "it is the network address of the subnet"); err != nil {
		return err
	}

	return db.Exclude(broadcast, "it is the broadcast address of the subnet")
}

// subnetAddresses returns the first and the last address of an IPv4 subnet:
// its network address, whose host bits are all zero, and its broadcast
// address, whose host bits are all one. No host can have them (RFC 1122,
// section 3.2.1.3), unless the subnet has a prefix of 31 bits, like a
// point-to-point link, where both are host addresses (RFC 3021). ok is false
// for such a subnet, for a subnet of a single address, and if subnet isn't
// an IPv4 subnet.
func subnetAddresses(subnet net.IPNet) (network, broadcast net.IP, ok bool) {
	ones, bits := subnet.Mask.Size()

	network = subnet.IP.Mask(subnet.Mask).To4()
	if network == nil || bits != 8*net.IPv4len || bits-ones < 2 {
		return nil, nil, false
	}

	broadcast = make(net.IP, net.IPv4len)
	for i := range broadcast {
		broadcast[i] = network[i] | ^subnet.Mask[i]
	}

	return network, broadcast, true
}
