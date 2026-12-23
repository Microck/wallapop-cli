# 0003: CLI-managed Galleton lifecycle

Superseded by [ADR 0004](0004-shared-galleton.md).

Up to v0.6.1 the CLI embedded a Galleton executable, extracted it, and ran it as a private
daemon under a supervisor of its own, with leases, ports, adapter files and a login service.
Persistent profiles in an encrypted vault, and migration of plain cookies only after a usable
token has arrived, were decided here and still hold.
