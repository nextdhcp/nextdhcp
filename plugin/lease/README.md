---
title: "lease"
date: 2019-09-20T19:00:00+02:00
draft: false
---

# lease

## Name

*lease* - configure the allowed lease time for an IP address

## Description

The *lease* plugin allows to configure the valid life-time of an IP address lease. It only sets the IP address lease time if no other plugin set it. The *lease* option SHOULD be used in almost all NextDHCP setups. A client that has an address configured by other means, and only asks for other parameters with a DHCPINFORM message, gets no lease time, as RFC 2131 requires. Without a lease time, clients get leases for one hour.

Clients are also told to renew their lease after about half of the lease time (T1), and to ask any server to extend it after about seven eighths of it (T2), with some random variation, so that they don't all renew their leases at the same time. The options 58 (`0x3a`) and 59 (`0x3b`) of the [*option*](../option) plugin configure other times.

## Syntax

```
lease DURATION
```

* **DURATION** is the duration for which a lease is valid, like `1h` or `1d`. It supports the units of Go's [time.ParseDuration](https://pkg.go.dev/time#ParseDuration), like `h`, `m` and `s` for hours, minutes and seconds, and `d` for days. Units can be combined, like `1h30m`. It must be at least `1s`.

## Examples

The following directives are all valid:

```
lease 1h
lease 1d3m
lease 3m30s
lease 7d
```

An example could look like:

```
192.168.0.1/24 {
    lease 1d
}
```