package mqtt

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadmeExamples checks that the examples of the README work, and that the
// first one publishes the address of each client that gets one, as the README
// says, and nothing else.
func TestReadmeExamples(t *testing.T) {
	const url = "tcp://localhost:1883"

	examples := test.Examples(t, "README.md")
	require.Len(t, examples, 2)

	for _, example := range examples {
		_, err := makeMqttPlugin(t, example)
		assert.NoError(t, err, example)
	}

	example := examples[0]
	require.Contains(t, example, url)

	mac := net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	ip := net.IP{10, 0, 0, 5}

	for name, tc := range map[string]struct {
		modifiers []dhcpv4.Modifier
		response  dhcpv4.MessageType
		gets      bool // whether the client gets its address
	}{
		"new client": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest), dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(ip))},
			response:  dhcpv4.MessageTypeAck,
			gets:      true,
		},
		"renewal": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest), dhcpv4.WithClientIP(ip)},
			response:  dhcpv4.MessageTypeAck,
			gets:      true,
		},
		"refused renewal": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithMessageType(dhcpv4.MessageTypeRequest), dhcpv4.WithClientIP(ip)},
			response:  dhcpv4.MessageTypeNak,
		},
		"offer": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithMessageType(dhcpv4.MessageTypeDiscover)},
			response:  dhcpv4.MessageTypeOffer,
		},
	} {
		t.Run(name, func(t *testing.T) {
			broker := newFakeBroker(t)

			m, err := makeMqttPlugin(t, strings.Replace(example, url, broker.url(), 1))
			require.NoError(t, err)
			m.Wrap(test.HandlerFunc(func(_ context.Context, _, res *dhcpv4.DHCPv4) error {
				res.UpdateOption(dhcpv4.OptMessageType(tc.response))
				res.YourIPAddr = ip
				return nil
			}))

			req, err := dhcpv4.New(append(tc.modifiers, dhcpv4.WithHwAddr(mac))...)
			require.NoError(t, err)
			res, err := dhcpv4.NewReplyFromRequest(req)
			require.NoError(t, err)
			require.NoError(t, m.ServeDHCP(context.Background(), req, res))
			m.wg.Wait()

			expected := map[string]string{}
			if tc.gets {
				expected = map[string]string{
					"/dhcp/hwaddr/00:aa:bb:cc:dd:ee": "10.0.0.5",
					"/dhcp/requested-ip/10.0.0.5":    `{"clientIP": "10.0.0.5"}`,
				}
			}

			// the broker has read all messages once it reads that the client
			// disconnects
			require.NoError(t, m.Cleanup())
			if broker.conns.Load() > 0 {
				select {
				case <-broker.disconnects:
				case <-time.After(5 * time.Second):
					t.Fatal("the client didn't disconnect")
				}
			}

			published := map[string]string{}
			for len(broker.published) > 0 {
				msg := <-broker.published
				published[msg.topic] = msg.payload
			}
			assert.Equal(t, expected, published)
		})
	}
}
