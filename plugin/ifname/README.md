---
title: "interface"
date: 2019-09-20T19:00:00+02:00
draft: false
---


# interface

## Name

*interface* - allows to configure the interface a subnet listener should bind to

## Description

By default NextDHCP tries to find the interface that has the IP address of the subnet to serve assigned.
As this may fail for various reasons the *interface* plugin can be used to tell NextDHCP which interface
should be used. This plugin/directive should **not** be use more than once.

A server block for a range, like `10.1.0.10 - 10.1.0.20`, serves the subnet of the interface that has the range. If the
networks of several interfaces have it, that's the one with the smallest network, unless this directive names another one.

If the host of NextDHCP isn't on the subnet of the server block, the server block must have the address of the subnet, like
`10.2.0.0/24`, not the one of a host, and this directive is required. It names the interface that receives the messages of
the DHCP relay agents on the subnet. The relay agents must send them to the first IPv4 address of the interface, which
NextDHCP then uses as its own address. Several server blocks can use the same interface for this.

## Syntax

```
interface IFNAME
```

* **IFNAME** is the name of the network interface as reported by `ifconfig` or `ip addr`. NextDHCP will error out if the interface does not exist

## Examples

The most basic example is to tell NextDHCP that it should serve a given subnet (10.1.0.1/8) on `eth0`:

```
10.1.0.1/8 {
    interface eth0
}
```

The following subnet is on the other side of a router, which forwards the DHCP messages of its clients to the address of
`eth0` as a relay agent:

```
10.2.0.0/24 {
    interface eth0
    range 10.2.0.100 10.2.0.200
    option router 10.2.0.1
}
```

Working with VLANs can also be implemented by using the `interface` directive:
(assuming *eth0.300* is a tagged VLAN port)

```
10.0.30.1/24 {
    interface eth0.300
}
```

