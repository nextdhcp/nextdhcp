package gotify

import (
	"context"
	"net"
	"net/url"
	"testing"

	"github.com/gotify/go-api-client/v2/client/message"
	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadmeExamples checks that the example of the README notifies about each
// client that gets an address, as the README says, and about no other.
func TestReadmeExamples(t *testing.T) {
	orig := notify
	t.Cleanup(func() { notify = orig })

	messages := make(chan string, 2)
	notify = func(srv *url.URL, token string, msg *message.CreateMessageParams) error {
		assert.Equal(t, "https://gotify.example.com", srv.String())
		assert.Equal(t, "Adk57Vkdh487", token)
		messages <- msg.Body.Title + ": " + msg.Body.Message
		return nil
	}

	examples := test.Examples(t, "README.md")
	require.Len(t, examples, 1)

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
			g, err := makeGotifyPlugin(t, examples[0])
			require.NoError(t, err)
			g.Wrap(test.HandlerFunc(func(_ context.Context, _, res *dhcpv4.DHCPv4) error {
				res.UpdateOption(dhcpv4.OptMessageType(tc.response))
				res.YourIPAddr = ip
				return nil
			}))

			req, err := dhcpv4.New(append(tc.modifiers, dhcpv4.WithHwAddr(mac), dhcpv4.WithOption(dhcpv4.OptHostName("laptop")))...)
			require.NoError(t, err)
			res, err := dhcpv4.NewReplyFromRequest(req)
			require.NoError(t, err)
			require.NoError(t, g.ServeDHCP(context.Background(), req, res))
			g.wg.Wait()

			if !tc.gets {
				assert.Empty(t, messages)
				return
			}

			require.Len(t, messages, 1)
			assert.Equal(t, "REQUEST by laptop: Client 00:aa:bb:cc:dd:ee has 10.0.0.5", <-messages)
		})
	}
}
