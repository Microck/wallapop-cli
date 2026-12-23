# 0004: One Galleton shared with other programs

## Decision

The CLI uses the Galleton daemon that all programs of the user share, through the Go SDK's
`client.Open`. Galleton owns installation, checksums, starting, stopping, locks, storage,
scheduled renewal and the renewal service. The CLI owns three things: `internal/cli/galleton.json`
(the exact release and its checksums), the `wallapop` provider definition, and the calls that
connect, use, renew and forget a session.

The first command that needs a session downloads Galleton. Commands that can answer without a
session never do.

The proxy is part of the registered provider, so scheduled renewals use it when no CLI runs.
Only `auth login`, `auth refresh` and `config set proxy` change it. Any other command with a
different proxy setting fails, so a forgotten variable cannot move an account to another
address.

After Wallapop blocks a request, the CLI pauses the provider for 15 minutes. Galleton saves the
pause.

## Tradeoffs

The first login needs access to GitHub's release downloads. Release binaries are smaller, and
`go install` builds behave the same as releases.

One renewal service renews for all programs, so turning it off affects all of them. The command
says so.

The provider definition must keep its credential fields. Galleton binds each session to them,
and a change makes saved sessions unusable.

## Moving from private daemons

`internal/cli/galleton_move.go` moves the sessions, pauses and renewal service of v0.6.1 and older.
Delete it once users of those versions have upgraded.

This supersedes ADR 0003.
