# siphon

Transfer databases, and back them up and restore them. MariaDB, PostgreSQL and
SQLite.

**siphon is being rebuilt and is not usable yet.** The previous implementation
was removed; features return one at a time as a Go library, with the `siphon`
binary as a thin caller of it. Nothing here is stable, so there is no user
documentation yet.

## Development

Requirements: [mise](https://mise.jdx.dev) and Docker or Podman. Nothing else
is installed on the host: no database, and no database client tools.

```sh
mise install          # Go, golangci-lint, goreleaser
mise run verify       # build, lint, unit tests
mise run check        # verify, and nothing behind its latest release
```

### Development stack

The example databases run in containers and publish no ports, so no
database listens on the host. Whatever talks to them runs in the stack's
`tools` container, which has Go and each engine's client tools
(`mariadb-dump`/`mariadb`, `pg_dump`/`psql`, `sqlite3`) and `ssh`.

```sh
mise run stack            # build and start the example databases
mise run doctor           # the container engine, and the tools in the image
mise run seed             # base "shop" dataset into every source and the SQLite file
mise run seed:vault       # the stack's passwords into its vault, for the *-vault connections
mise run test:integration # integration tests, in the tools container
mise run siphon -- conn test src   # siphon in the tools container
mise run shell            # a shell there: siphon on the PATH, with completions
mise run stack:down       # stop, keep data
mise run stack:reset      # remove data, keys, the vault and backups
```

| Service | Address in the stack | Notes |
| --- | --- | --- |
| `maria-src` | `maria-src:3306` | MariaDB 13.1, source |
| `maria-dst` | `maria-dst:3306` | MariaDB 11.8, destination |
| `pg-src` | `pg-src:5432` | PostgreSQL 19, source |
| `pg-dst` | `pg-dst:5432` | PostgreSQL 18, destination |
| `remote` | `remote:22` (SSH only) | forwarding-only sshd; MariaDB on its `localhost:3306` and PostgreSQL on its `localhost:5432` listen on loopback and are reachable only through it |

Every database is `shop`, user `siphon`, password `siphonpass` (MariaDB root
password `rootpass`). The `state` volume, which the tools container mounts at
`/state`, holds the SSH hop's keys and an ssh config naming it
`siphon-remote`, the SQLite file (`/state/sqlite/shop.db`), backups
(`/state/backups`), the vault (`/state/vault`) and the agent's socket
(`/state/agent/agent.sock`).

`.siphon/config.yaml` names the stack's connections, which resolve only in
the tools container:

| Connection | What it is |
| --- | --- |
| `src`, `pg-src` | the sources' `shop`, read-only |
| `dst`, `pg-dst` | the destinations' `shop` |
| `dst-server`, `pg-dst-server` | the destination servers, without a database |
| `remote`, `remote-pg` | the databases behind `remote`, through `siphon-remote`, read-only |
| `lite` | the SQLite file |
| `src-vault`, `dst-vault`, `pg-src-vault`, `pg-dst-vault`, `remote-vault`, `remote-pg-vault` | the same servers, with the password in the vault |

`mise run seed:vault` (`stack/seedvault`) keeps the passwords of the
`*-vault` connections in the stack's vault under the passphrase `siphon`:
the sources' are used without asking, the destinations' after a yes each
time. To use them, run the agent in one `mise run shell` and the commands in
another, which reach it through the socket in the state volume:

```sh
siphon agent run          # first shell: the agent, which asks here
siphon agent unlock       # second shell: passphrase siphon
siphon conn test src-vault dst-vault
```

More data for the sources, beside `shop`:

```sh
mise run fixture:objects  # views, triggers, routines and events in shop
mise run fixture:large    # a 300,000-row table in shop
mise run fixture:edge     # awkward data in shop: quoted names, binary, 4-byte UTF-8, NULLs
mise run fixture:app      # MariaDB: an app database of its own, and an empty one on maria-dst
```

The integration tests make databases and users of their own and only read
`shop`; they need `mise run stack` and `mise run seed`.

`SIPHON_ENGINE=podman` uses Podman instead of Docker. `SIPHON_STACK` names
the compose project (`siphon-dev` by default), so two checkouts can each run
a stack.

## License

Apache-2.0. See [LICENSE](LICENSE).
