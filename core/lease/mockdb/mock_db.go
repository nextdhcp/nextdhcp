package mockdb

import (
	"context"
	"net"
	"time"

	"github.com/nextdhcp/nextdhcp/core/lease"
	"github.com/stretchr/testify/mock"
)

// MockDatabase is used to simplify testing code that requires a lease.Database
type MockDatabase struct {
	mock.Mock
}

// Leases implements the lease.Database interface
func (m *MockDatabase) Leases(context.Context) ([]lease.Lease, error) {
	args := m.Called()

	return args.Get(0).([]lease.Lease), args.Error(1)
}

// ReservedAddresses implements the lease.Database interface
func (m *MockDatabase) ReservedAddresses(context.Context) (lease.ReservedAddressList, error) {
	args := m.Called()

	return args.Get(0).([]lease.ReservedAddress), args.Error(1)
}

// Lease implements the lease.Database interface
func (m *MockDatabase) Lease(_ context.Context, ip net.IP, cli lease.Client, leaseTime time.Duration, renew bool) (time.Duration, error) {
	args := m.Called(ip, cli, leaseTime, renew)
	return args.Get(0).(time.Duration), args.Error(1)
}

// Reserve implements the lease.Database interface
func (m *MockDatabase) Reserve(_ context.Context, ip net.IP, cli lease.Client) error {
	return m.Called(ip, cli).Error(0)
}

// Release implements the lease.Database interface
func (m *MockDatabase) Release(_ context.Context, ip net.IP, cli *lease.Client) error {
	return m.Called(ip, cli).Error(0)
}

// DeleteReservation implements the lease.Database interface
func (m *MockDatabase) DeleteReservation(_ context.Context, ip net.IP, cli *lease.Client) error {
	return m.Called(ip, cli).Error(0)
}

// ReserveStatic implements the lease.StaticReserver interface
func (m *MockDatabase) ReserveStatic(_ context.Context, r lease.ReservedAddress) error {
	return m.Called(r).Error(0)
}

// RemoveStaticConflicts implements the lease.StaticReserver interface
func (m *MockDatabase) RemoveStaticConflicts(context.Context) error {
	return m.Called().Error(0)
}

// Decline implements the lease.Decliner interface
func (m *MockDatabase) Decline(_ context.Context, ip net.IP, cli lease.Client, until time.Time) error {
	return m.Called(ip, cli, until).Error(0)
}

// ClientRecords implements the lease.ClientFinder interface
func (m *MockDatabase) ClientRecords(_ context.Context, cli lease.Client) ([]lease.ClientRecord, error) {
	args := m.Called(cli)

	records, _ := args.Get(0).([]lease.ClientRecord)

	return records, args.Error(1)
}

// compile time checks
var (
	_ lease.Database       = &MockDatabase{}
	_ lease.StaticReserver = &MockDatabase{}
	_ lease.Decliner       = &MockDatabase{}
	_ lease.ClientFinder   = &MockDatabase{}
)
