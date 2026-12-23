# Saved sessions

`wallapop auth login` hands the browser cookie to [Galleton](https://github.com/Microck/galleton),
a small program that stores it encrypted and renews it. The first login downloads Galleton and
checks its checksum. It needs no setup. Other programs that use Galleton share the same one.

## Background renewal

Galleton stops ten minutes after its last use and starts again when a command needs it. To keep
sessions renewed all the time, let it start when you log in to your computer:

```sh
wallapop auth service enable
wallapop auth service status
wallapop auth service disable
```

Every program that uses Galleton shares this one service, so `disable` stops background renewal
for all of them. Saved sessions stay. Nothing turns the service on or off without asking.

For a container or your own supervisor, run `galleton serve` from the `bin` folder of the
directory below.

## Proxy

`WALLAPOP_PROXY`, or `proxy` in config.toml, sends all Wallapop traffic through one `http`,
`https`, `socks5` or `socks5h` proxy, renewals included. The variable wins over the file. With
`socks5h` the proxy resolves host names too. Nothing falls back to a direct connection: an
unreachable proxy fails with exit 6, an invalid one with exit 2. config.toml is world-readable,
so a proxy with credentials goes in `WALLAPOP_PROXY` only. Galleton stores the proxy encrypted.

Saved sessions keep the proxy they were set up with. A command with another proxy setting, or
none, is refused. To switch, use `wallapop config set proxy`, or set the variable and run
`wallapop auth refresh`. A `watch` or MCP server that is already running keeps the setting it
started with, so restart it afterwards.

`watch service install` puts `WALLAPOP_PROXY` into its unit and refuses one with credentials. On
Windows, set the proxy with `wallapop config set proxy` instead.

## Blocks and pauses

When Wallapop's CloudFront refuses a request with a 403 page, or answers 429, the command exits
5 and session renewals pause for 15 minutes. The pause survives restarts, and
`auth service status` shows it as `paused_until`. Commands keep using a valid access token
meanwhile. Once it needs renewing they exit 5 and name the time the pause ends.

A CloudFront page during a renewal keeps the session. Galleton waits and tries again. Renewals are
at least one second apart across all profiles.

## Storage

Galleton's directory is `$XDG_CONFIG_HOME/galleton` on Linux, `~/Library/Application
Support/galleton` on macOS and `%AppData%\galleton` on Windows. It holds the encrypted sessions,
the key and the local API token. Do not share it or put it in public backups. Other programs
running as the same user can read it. `WALLAPOP_GALLETON_DIR` gives the CLI a separate Galleton
in another directory.

`credentials.toml` holds a session ID and account details, not the cookie. A cookie saved by an
old release moves to Galleton on its first use, and leaves the file once a usable token has
arrived.

## Upgrading from v0.6.1 or older

Those releases kept sessions in `galleton/` next to `credentials.toml`. The first command that
needs a session moves them, along with any pause and the background renewal service, and then
deletes that directory. No new login is needed. If something cannot move, the command says so and
keeps the directory.

If you used a proxy, the first command may refuse to run, because those releases did not save which
proxy it was. Check the proxy setting and run `wallapop auth refresh` once.

Restart `watch run` and MCP processes that ran during the upgrade.

## When a session stops working

Wallapop can end a session at any time. Commands then exit 3 and ask for `wallapop auth login`
with a fresh cookie export. `auth status` reads local data only, and `--check` asks for a usable
token. `auth logout` and `profile remove` delete the saved session, but do not log the browser out.
If the deletion fails, the reference stays so the command can run again.

`WALLAPOP_SESSION_TOKEN` is for CI. It bypasses Galleton and is never saved.
