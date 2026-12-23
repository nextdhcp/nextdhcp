---
title: "bootfile"
date: 2026-12-23T19:00:00+02:00
draft: false
---

# bootfile

## Name

*bootfile* - sets the boot file for clients that boot from the network

## Description

The *bootfile* plugin tells clients that boot from the network (PXE) which file to load. Computers can only run a boot file
that is made for their firmware and their processor, so there's one for each boot mode. The plugin finds out the boot mode
of a client by the architecture that it sends (option 93). Other clients don't send one, and get no boot file. Neither does
a client whose boot mode has none configured.

The clients load the file from the server that the *next-server* directive names, or from the host of NextDHCP without one.
NextDHCP doesn't serve the file itself, so a TFTP server must run there.

## Syntax

```
bootfile {
    MODE FILE
    ...
}
```

* **MODE** is the boot mode of the clients that get the file:
  * `bios` for x86 computers with a BIOS, or with UEFI in legacy mode. `legacy` is the same
  * `uefi` for x86 computers with UEFI
  * `uefi-arm64` for 64-bit ARM computers with UEFI
* **FILE** is the name of the boot file on the server

## Examples

```
192.168.0.1/24 {
    range 192.168.0.100 192.168.0.200
    next-server 192.168.0.2
    bootfile {
        bios pxelinux.0
        uefi bootx64.efi
        uefi-arm64 bootaa64.efi
    }
}
```
