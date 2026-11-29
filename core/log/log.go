// Package log has the fields that NextDHCP adds to what it logs about a DHCP
// request. NextDHCP logs with zerolog.
package log

import (
	"context"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/rs/zerolog"
)

type requestFieldsKey struct{}

// requestFields are the fields that are logged about a DHCP request: their
// names, each followed by its value.
type requestFields []any

// Run implements zerolog.Hook: it adds the fields to a message that is
// logged.
func (f requestFields) Run(e *zerolog.Event, _ zerolog.Level, _ string) {
	e.Fields([]any(f))
}

// AddRequestFields returns a new context.Context that has the given request assigned
func AddRequestFields(parent context.Context, req *dhcpv4.DHCPv4) context.Context {
	fields := requestFields{
		"hwaddr", req.ClientHWAddr.String(),
		"xid", req.TransactionID.String(),
		"secs", req.NumSeconds,
		"msgtype", req.MessageType().String(),
	}

	if req.HostName() != "" {
		fields = append(fields, "hostname", req.HostName())
	}

	return context.WithValue(parent, requestFieldsKey{}, fields)
}

// With returns a logger that logs what parent does, with the fields of the
// request that is assigned to ctx, see AddRequestFields. It returns parent if
// no request is assigned to ctx.
func With(ctx context.Context, parent zerolog.Logger) zerolog.Logger {
	fields, ok := ctx.Value(requestFieldsKey{}).(requestFields)
	if !ok {
		return parent
	}

	return parent.Hook(fields)
}
