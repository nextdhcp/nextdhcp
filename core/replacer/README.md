# Replacer

Replacer allows to access certain DHCP message properties.
It may be used to construct log messages, message bodies for
notifications or may be used for conditions. 

## Syntax

The package is capable of replacing pre-defined keys as well as
custom keys provided by various plugins. If operating on a text
string the replacer expects keys to be encapsulated in `{}`. For example,
`{clientip}` will be replaced with the IP address of the client.

## Predefined keys

The following table lists all replacement keys that are supported by
default:

| KEY         | EXAMPLE              | DESCRIPTION                         |
|-------------|----------------------|-------------------------------------|
| msgtype     | "DISCOVER", "REQUEST"| The message type                    |
| yourip      | "10.0.0.1"           | The IP address the client gets, or "0.0.0.0" if it gets none |
| clientip    | "192.168.0.100"      | The current IP address of the client, or "0.0.0.0" if it has none, like a client that asks for a new one |
| hwaddr      | "de:ad:be:ef:01:02"  | The MAC address of the client       |
| requestedip | "192.168.0.101"      | The IP requested by the client, or nothing if it requests none |
| hostname    | "example.com"        | The hostname of the client          |
| gwip        | "10.17.0.2"          | The IP address of the relay host, or "0.0.0.0" if there is none |
| state       | "renew", "binding"   | The current state of the client     |

## Options

The replacer also allows access to well-known DHCPv4 options by prefixing the option name with `">"`.
For a list of available options see the documentation of the [option package](../option/README.md).
An option that the message of the client doesn't have is replaced with nothing, and is equal to `''` in a condition.

## Example

The template

```
Client {hostname} ({hwaddr}) requested {requestedip}
```

will result in 

```
Client ubundu-lab-1 (de:ad:be:ef:01:02) requested 10.1.0.2
```
