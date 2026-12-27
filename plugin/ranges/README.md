---
title: "range"
date: 2019-09-20T19:00:00+02:00
draft: false
---

# range

## Name

*range* - configure a range of IP address to be leased

## Description

The *range* plugin allows to dynamically lease IP addresses to requesting clients. Each client requesting 
will be assigned an IP address from one of the configured ranges. If the client has already been assigned
an address (i.e. in RENEWING state) it will get the very same address assigned, also after its lease expired
or it released the address, unless another client got the address meanwhile. A new client gets the address it
asks for, if that is available, or else an address that no client had before, or, if there is none left, the
one that wasn't leased for the longest time. If the `range` plugin is
not able to find a suitable address it logs a warning, and the next plugin will be called. Typically, the `range` plugin should
be one of the last plugins used. This plugin may be specified multiple times per DHCP server block.
IP addresses that the [*static*](../static) plugin of the server block assigns to clients are never
leased to other clients. Neither are the address of the server itself and the network and broadcast
addresses of the subnet, which a range may include.

NextDHCP tells clients apart by the client identifier they send (option 61), as RFC 2131 requires, and by
their MAC address if they don't send one. So a computer that sends another identifier than before, for
example as its operating system was installed anew, is another client and may get another address, while
a client that keeps its identifier keeps its address if its network interface is replaced. Clients that
share a MAC address, like a container and its host, get addresses of their own if they send different
identifiers. The [*static*](../static) plugin always goes by the MAC address.

A client that sends an identifier, but has a lease that NextDHCP only knows the MAC address of, keeps the
address if it asks for it, as clients do when they renew their lease or reboot. That's the case for the
leases of older versions of NextDHCP, which ignored the identifiers.

A client that reboots asks to keep the address it had, without naming a server. NextDHCP only answers
it if the lease database has a record of the client, as RFC 2131 requires: it acknowledges the address
if the client still has it, and refuses it with a DHCPNAK if the client has another one. If NextDHCP
has no record of the client, it doesn't answer at all, and logs a warning, as another DHCP server on
the network may have leased the address to the client. The client then asks for a new address once it
stops waiting for an answer, which takes a few seconds or more, depending on the client. That's the
case for every client that reboots after the leases were lost, for example after NextDHCP restarted
or reloaded its configuration with the `memory` database driver. A client that asks for an address
of another network is always refused.

If the DHCP server of a client doesn't answer when the client renews its lease, the client asks all servers to
extend it. NextDHCP extends the lease if the address is one of the ranges and free, but it doesn't refuse an
address that it doesn't lease itself, as another DHCP server may have leased it to the client.

Before NextDHCP offers a client an address that it didn't have before, it checks whether another device on the
network uses the address, and offers another one if so. This takes about a second, and the [*probe*](../probe)
directive turns it off.

A client releases its address with a DHCPRELEASE message. A client that finds that another device on
the network already uses the address it was given declines it with a DHCPDECLINE message. The address is
then not leased to another client for an hour, and NextDHCP logs a warning, as the other device may have the
address configured: give that device an address outside the ranges. If it's a client whose lease NextDHCP
doesn't know, it keeps the address when it renews the lease. Only the client that has the address can
release or decline it.

## Syntax

```
range START_IP END_IP
```

* **START_IP** is the (inclusive) start IP of the range (like `192.168.0.1`)
* **END_IP** is the (inclusive) end IP of the range (like `192.168.0.100`)

Both must be addresses of the subnet of the server block: NextDHCP fails to load a Dhcpfile with a range outside of it.

## Examples

The following example allows dynamic clients to receive IP addresses from two different pools:

```
192.168.0.1/24 {
    range 192.168.0.100 192.168.0.150
    range 192.168.0.200 192.168.0.250
}
```