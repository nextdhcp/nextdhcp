---
title: "probe"
date: 2026-12-23T19:00:00+02:00
draft: false
---

# probe

## Name

*probe* - turns the check whether a device already uses a new IP address on or off

## Description

Before NextDHCP offers a client a new IP address of a [*range*](../ranges), it checks whether another device on the
network uses the address, for example because it is configured with it, as RFC 2131 recommends. If one does, NextDHCP logs
a warning, offers the client another address, and doesn't lease the used one for an hour. Devices with a fixed address
should have one outside of the ranges.

The device may also be a client whose lease NextDHCP doesn't know, for example because another DHCP server leased it the
address before, or because the leases of the `memory` database driver were lost. It keeps the address when it renews its
lease. If it reboots before that, it may get another one in this hour, as it doesn't use the address then.

If no device uses the address, the check takes about a second, which a new client waits longer for its address. A client
that gets the address that it has or had before doesn't wait, as NextDHCP only checks an address before it offers it to
the client for the first time.

NextDHCP asks for the address with ARP requests. If the client asks for the address itself, an answer from its MAC address
doesn't count, as the client may still have the address from before. Otherwise it counts, as another device may have the
same MAC address, like another container on the same host. So a client that still uses an address, but doesn't ask for it,
gets another one if NextDHCP doesn't know that it has the address.

ARP doesn't reach subnets that the host of NextDHCP isn't on, whose clients it serves through DHCP relay agents, so NextDHCP
pings the address there. It doesn't find devices that don't answer a ping, for example because of a firewall, and it can't
tell whether it's the client itself that answers, also if the client asks for the address.

Turn the check off if new clients must get their address without delay, or if a device on the network answers ARP requests
for addresses that it doesn't use, like some routers that are configured for proxy ARP: NextDHCP would find all addresses
to be used then.

The check only applies to addresses of ranges. The [*static*](../static) plugin has one of its own, which this directive
doesn't turn off.

## Syntax

```
probe on|off
```

* **on** checks new addresses. This is the default
* **off** offers them without a check

## Examples

```
192.168.0.1/24 {
    probe off
    range 192.168.0.100 192.168.0.200
}
```
