package bootfile

import (
	"context"
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/nextdhcp/nextdhcp/plugin/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBootfileServeDHCP(t *testing.T) {
	// a computer can't run the boot files for another architecture
	bootFiles := map[BootMode]string{BIOS: "pxelinux.0", UEFI: "bootx64.efi", UEFIARM64: "bootaa64.efi"}

	for name, tc := range map[string]struct {
		bootFiles map[BootMode]string // bootFiles if not set
		modifiers []dhcpv4.Modifier
		bootFile  string
	}{
		// clients that don't boot from the network don't send their
		// architecture, and get no boot file
		"no architecture": {},
		"BIOS": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithOption(dhcpv4.OptClientArch(iana.INTEL_X86PC))},
			bootFile:  "pxelinux.0",
		},
		"UEFI": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithOption(dhcpv4.OptClientArch(iana.EFI_X86_64))},
			bootFile:  "bootx64.efi",
		},
		"UEFI on ARM64": {
			modifiers: []dhcpv4.Modifier{dhcpv4.WithOption(dhcpv4.OptClientArch(iana.EFI_ARM64))},
			bootFile:  "bootaa64.efi",
		},
		"UEFI on ARM64, only configured for x86": {
			bootFiles: map[BootMode]string{BIOS: "pxelinux.0", UEFI: "bootx64.efi"},
			modifiers: []dhcpv4.Modifier{dhcpv4.WithOption(dhcpv4.OptClientArch(iana.EFI_ARM64))},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.bootFiles == nil {
				tc.bootFiles = bootFiles
			}

			nextCalled := false
			p := &Plugin{
				Bootfile: tc.bootFiles,
				Next: test.HandlerFunc(func(context.Context, *dhcpv4.DHCPv4, *dhcpv4.DHCPv4) error {
					nextCalled = true
					return nil
				}),
			}

			req, err := dhcpv4.NewDiscovery(net.HardwareAddr{0, 1, 2, 3, 4, 5}, tc.modifiers...)
			require.NoError(t, err)

			res, err := dhcpv4.NewReplyFromRequest(req)
			require.NoError(t, err)

			require.NoError(t, p.ServeDHCP(context.Background(), req, res))
			assert.True(t, nextCalled, "the request must be passed to the next handler")
			assert.Equal(t, tc.bootFile, res.BootFileNameOption())
		})
	}
}

// TestPXEOptions checks that the response to a network-booting client has the
// options with its architecture, its network interface and its machine
// identifier, which RFC 4578, section 2, has all packets of PXE clients and
// servers have, and that other clients don't get them.
func TestPXEOptions(t *testing.T) {
	p := &Plugin{Bootfile: map[BootMode]string{UEFI: "bootx64.efi"}}
	p.Wrap(test.NoOpHandler)

	options := map[dhcpv4.OptionCode][]byte{
		dhcpv4.OptionClientSystemArchitectureType:     {0, 7},
		dhcpv4.OptionClientNetworkInterfaceIdentifier: {1, 3, 16},
		dhcpv4.OptionClientMachineIdentifier:          append([]byte{0}, make([]byte, 16)...),
	}

	for name, pxe := range map[string]bool{"PXE client": true, "other client": false} {
		t.Run(name, func(t *testing.T) {
			req, err := dhcpv4.NewDiscovery(net.HardwareAddr{0x00, 0xaa, 0xbb, 0xcc, 0xdd, 0xee})
			require.NoError(t, err)
			if pxe {
				for code, value := range options {
					req.UpdateOption(dhcpv4.OptGeneric(code, value))
				}
			}

			res, err := dhcpv4.NewReplyFromRequest(req)
			require.NoError(t, err)
			require.NoError(t, p.ServeDHCP(context.Background(), req, res))

			for code, value := range options {
				if pxe {
					assert.Equal(t, value, res.Options.Get(code), code)
				} else {
					assert.False(t, res.Options.Has(code), code)
				}
			}
		})
	}
}
