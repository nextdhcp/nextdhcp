package socket

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// echoConn stands in for the ICMP socket: its reads return what answer makes
// of the last request that was written to it, and then pass their deadline.
type echoConn struct {
	fakeARPConn
	answer func(t *testing.T, request *icmp.Echo, n int) (packets []arpRead, from net.IP) // n requests were written
	from   net.IP
	t      *testing.T
}

func (c *echoConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := c.fakeARPConn.WriteTo(b, addr)
	if err != nil {
		return n, err
	}

	msg, err := icmp.ParseMessage(1, b)
	require.NoError(c.t, err)
	assert.Equal(c.t, ipv4.ICMPTypeEcho, msg.Type)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads, c.from = c.answer(c.t, msg.Body.(*icmp.Echo), len(c.written))

	return n, nil
}

func (c *echoConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, _, err := c.fakeARPConn.ReadFrom(b)
	return n, &net.IPAddr{IP: c.from}, err
}

// TestProbeICMP checks that a device uses an address if it answers an ICMP
// echo request to it, and that nothing else counts as an answer.
func TestProbeICMP(t *testing.T) {
	ctx := context.Background()
	ip, other := net.IP{10, 0, 0, 10}, net.IP{10, 0, 0, 11}

	message := func(t *testing.T, typ icmp.Type, body icmp.MessageBody) []arpRead {
		t.Helper()

		b, err := (&icmp.Message{Type: typ, Body: body}).Marshal(nil)
		require.NoError(t, err)

		return []arpRead{{frame: []byte("not ICMP")}, {frame: b}}
	}

	for name, tc := range map[string]struct {
		answer   func(t *testing.T, request *icmp.Echo, n int) ([]arpRead, net.IP)
		used     bool
		requests int
	}{
		"answered": {
			answer: func(t *testing.T, request *icmp.Echo, _ int) ([]arpRead, net.IP) {
				return message(t, ipv4.ICMPTypeEchoReply, request), ip
			},
			used:     true,
			requests: 1,
		},
		"answered after a lost request": {
			answer: func(t *testing.T, request *icmp.Echo, n int) ([]arpRead, net.IP) {
				if n == 1 {
					return nil, nil
				}
				return message(t, ipv4.ICMPTypeEchoReply, request), ip
			},
			used:     true,
			requests: 2,
		},
		"silent": {
			answer:   func(*testing.T, *icmp.Echo, int) ([]arpRead, net.IP) { return nil, nil },
			requests: 3,
		},
		"reply of another device": {
			answer: func(t *testing.T, request *icmp.Echo, _ int) ([]arpRead, net.IP) {
				return message(t, ipv4.ICMPTypeEchoReply, request), other
			},
			requests: 3,
		},
		// this host may ping the address for another reason
		"reply to another request": {
			answer: func(t *testing.T, request *icmp.Echo, _ int) ([]arpRead, net.IP) {
				return message(t, ipv4.ICMPTypeEchoReply, &icmp.Echo{ID: request.ID, Data: []byte("ping")}), ip
			},
			requests: 3,
		},
		"request of the device": {
			answer: func(t *testing.T, request *icmp.Echo, _ int) ([]arpRead, net.IP) {
				return message(t, ipv4.ICMPTypeEcho, request), ip
			},
			requests: 3,
		},
		// what the relay agent, a router, says if no device answers it
		"host unreachable": {
			answer: func(t *testing.T, _ *icmp.Echo, _ int) ([]arpRead, net.IP) {
				return message(t, ipv4.ICMPTypeDestinationUnreachable, &icmp.DstUnreach{Data: make([]byte, 28)}), other
			},
			requests: 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &echoConn{t: t, answer: tc.answer}
			stubICMPListener(t, conn, nil)

			used, err := ProbeICMP(ctx, ip)
			require.NoError(t, err)
			assert.Equal(t, tc.used, used)
			assert.Len(t, conn.written, tc.requests)
			assert.Equal(t, &net.IPAddr{IP: ip}, conn.to[0])
			assert.True(t, conn.closed)
		})
	}

	t.Run("no route", func(t *testing.T) {
		conn := &echoConn{t: t, fakeARPConn: fakeARPConn{writeErr: syscall.ENETUNREACH}}
		stubICMPListener(t, conn, nil)

		_, err := ProbeICMP(ctx, ip)
		assert.ErrorIs(t, err, syscall.ENETUNREACH)
		assert.True(t, conn.closed)
	})

	t.Run("listen error", func(t *testing.T) {
		stubICMPListener(t, nil, errors.New("operation not permitted"))

		_, err := ProbeICMP(ctx, ip)
		assert.ErrorContains(t, err, "operation not permitted")
	})

	t.Run("canceled", func(t *testing.T) {
		stubICMPListener(t, &echoConn{t: t}, nil)

		ctx, cancel := context.WithCancel(ctx)
		cancel()

		_, err := ProbeICMP(ctx, ip)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// stubICMPListener makes ProbeICMP use conn.
func stubICMPListener(t *testing.T, conn net.PacketConn, err error) {
	t.Helper()

	orig := icmpListenPacket
	t.Cleanup(func() { icmpListenPacket = orig })

	icmpListenPacket = func() (net.PacketConn, error) { return conn, err }
}

// TestProbeICMPSocket asks this host itself, through a real socket.
func TestProbeICMPSocket(t *testing.T) {
	conn, err := icmpListenPacket()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skip("opening a raw ICMP socket is not permitted")
	}
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	start := time.Now()
	used, err := ProbeICMP(context.Background(), net.IP{127, 0, 0, 1})
	require.NoError(t, err)
	assert.True(t, used)
	assert.Less(t, time.Since(start), probeInterval, "it waited although the address answered")
}
