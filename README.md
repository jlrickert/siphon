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
mise run check        # build, lint, unit tests, and nothing behind its latest release
```

### Development stack

The example databases run in containers and publish no ports, so no
database listens on the host. Whatever talks to them runs in the stack's
`tools` container, which has Go and each engine's client tools
(`mariadb-dump`/`mariadb`, `pg_dump`/`psql`, `sqlite3`) and `ssh`.

```sh
mise run stack            # build and start the example databases
mise run doctor           # the container engine, and the tools in the image
mise run seed             # base "shop" dataset into every source database
mise run test:integration # integration tests, in the tools container
mise run shell            # a shell there: siphon on the PATH, with completions
mise run stack:down       # stop, keep data
mise run stack:reset      # remove data and keys
```

| Service | Address in the stack | Notes |
| --- | --- | --- |
| `maria-src` | `maria-src:3306` | MariaDB 13.1, source |
| `maria-dst` | `maria-dst:3306` | MariaDB 11.8, destination |
| `pg-src` | `pg-src:5432` | PostgreSQL 19, source |
| `pg-dst` | `pg-dst:5432` | PostgreSQL 18, destination |
| `remote` | `remote:22` (SSH only) | forwarding-only sshd; MariaDB on its `localhost:3306` and PostgreSQL on its `localhost:5432` listen on loopback and are reachable only through it |

Every database is `shop`, user `siphon`, password `siphonpass` (MariaDB root
password `rootpass`). The SSH hop's keys and an ssh config naming it
`siphon-remote` are in a volume that the tools container mounts at `/state`.

`SIPHON_ENGINE=podman` uses Podman instead of Docker. `SIPHON_STACK` names
the compose project (`siphon-dev` by default), so two checkouts can each run
a stack.

## License

Apache-2.0. See [LICENSE](LICENSE).
