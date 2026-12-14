# 3. Check destination addresses when dialing

Status: accepted

## Context

The relay sends requests to URLs that its users choose, from inside its own network. Without a limit, a destination such as `http://169.254.169.254/` would turn it into a proxy to the cloud metadata service.

Checking the URL when it is saved is not enough. A name can resolve to a public address during the check and to `127.0.0.1` a moment later (DNS rebinding), and a public server can redirect to an internal one.

## Decision

The check runs in `net.Dialer.Control`, which Go calls after name resolution and before `connect`, with the exact address it is about to use. There is no gap between the check and the use.

- IPv4 uses a deny list: private, loopback, link-local, carrier-grade NAT and the reserved ranges.
- IPv6 uses an allow list: only global unicast space, without the ranges that embed IPv4 addresses (6to4, Teredo).
- Redirects are not followed, and a redirect counts as a failed attempt.
- Proxy variables from the environment are ignored, because a proxy would open the final connection out of reach of the check.
- `APP_ENV=development` adds loopback and plain http, and nothing else. Metadata and private addresses stay blocked.

A blocked address goes straight to the dead-letter state, since retrying cannot help. Replay is available if the DNS record was wrong.

## Consequences

- Receivers on a private network are not supported. Adding them should be an explicit list of allowed ranges, not a switch that turns the check off.
- The check covers addresses, not ports. Any port of a public host can be reached over TLS.
