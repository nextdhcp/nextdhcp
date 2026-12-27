package servername

import (
	"fmt"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/nextdhcp/nextdhcp/core/dhcpserver"
	"github.com/nextdhcp/nextdhcp/plugin"
)

func init() {
	caddy.RegisterModule(serverNamePlugin{})
	dhcpserver.RegisterHandlerDirective("servername", setupServerName)
}

// CaddyModule returns the Caddy module information.
func (serverNamePlugin) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "dhcp.handlers.servername",
		New: func() caddy.Module { return new(serverNamePlugin) },
	}
}

// Wrap implements plugin.Middleware.
func (s *serverNamePlugin) Wrap(next plugin.Handler) plugin.Handler {
	s.next = next
	return s
}

func setupServerName(h dhcpserver.Helper) (caddy.Module, error) {
	p := new(serverNamePlugin)
	return p, p.UnmarshalCaddyfile(h.Dispenser)
}

// UnmarshalCaddyfile sets up the plugin from the servername directive of a
// server block.
func (s *serverNamePlugin) UnmarshalCaddyfile(c *caddyfile.Dispenser) error {
	if !c.Next() {
		return c.ArgErr()
	}

	if !c.NextArg() {
		return c.ArgErr()
	}

	serverName := c.Val()

	if len(c.RemainingArgs()) > 0 || c.Next() {
		return c.ArgErr()
	}

	if err := checkServerName(serverName); err != nil {
		return c.WrapErr(err)
	}

	s.ServerName = serverName

	return nil
}

// Validate checks the server name of a JSON config like UnmarshalCaddyfile
// checks the one of a Dhcpfile.
func (s *serverNamePlugin) Validate() error {
	return checkServerName(s.ServerName)
}

// maxServerName is the length of the longest name that fits into the 'sname'
// field of a message, which has 64 octets and ends with a null character (RFC
// 2131, section 2).
const maxServerName = 63

// checkServerName returns an error if clients would only get a part of name.
func checkServerName(name string) error {
	if len(name) > maxServerName {
		return fmt.Errorf("server name %s is too long: it has %d characters, and only %d fit into a message", name, len(name), maxServerName)
	}

	return nil
}

// Interface guards
var (
	_ caddy.Validator       = (*serverNamePlugin)(nil)
	_ caddyfile.Unmarshaler = (*serverNamePlugin)(nil)
	_ plugin.Middleware     = (*serverNamePlugin)(nil)
)
