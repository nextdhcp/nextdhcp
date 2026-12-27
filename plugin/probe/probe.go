// Package probe implements the probe directive, which turns off the check
// whether a device uses an IP address before a client is offered it.
package probe

import (
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
)

func init() {
	dhcpserver.RegisterDirective("probe", setupProbe)
}

func setupProbe(c dhcpserver.Helper) error {
	for c.Next() {
		if !c.NextArg() {
			return c.ArgErr()
		}

		switch c.Val() {
		case "on":
			c.Server.DisableProbe = false
		case "off":
			c.Server.DisableProbe = true
		default:
			return c.SyntaxErr("on or off")
		}

		if c.NextArg() {
			return c.ArgErr()
		}
	}

	return nil
}
