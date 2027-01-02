# The development stack

Example databases in containers, for developing and testing siphon. Every
credential here is throwaway. `mise run stack` starts it, `mise run seed`
loads the base dataset, and whatever talks to a database runs in the `tools`
container (`mise run shell`, `stack/stack.sh run CMD...`).

| Service | Address in the stack | Notes |
| --- | --- | --- |
| `maria-src` | `maria-src:3306` | MariaDB 13.1, source |
| `maria-dst` | `maria-dst:3306` | MariaDB 11.8, destination |
| `maria-old` | `maria-old:3306` | MariaDB 10.3, source: what people move away from |
| `maria-log` | `maria-log:3306` | MariaDB 11.8 with a binary log, destination |
| `pg-src` | `pg-src:5432` | PostgreSQL 19, source |
| `pg-dst` | `pg-dst:5432` | PostgreSQL 18, destination |
| `remote` | `remote:22` (SSH only) | forwarding-only sshd; a MariaDB on its `localhost:3306` and a PostgreSQL on its `localhost:5432` are reachable only through it |

Every database is `shop`, user `siphon`, password `siphonpass` (MariaDB root
password `rootpass`).

Things to keep true:

- No service has a `ports:` entry: nothing that holds data listens on the
  host.
- Sources run the newest release of their engine and destinations an older
  supported one, marked `older on purpose`, so a move always crosses
  versions. `maria-old` is a source of a release out of support, for moves
  onto a newer server. The client tools come from each project's own package
  repository, at the sources' release.
- `tools` is behind a compose profile: it is not started with the stack but
  run for one command, with the working tree it was called from at `/src`.
  So several worktrees can share one stack.
- The `state` volume is at `/state`, outside the source tree, and the tools
  container is told so in `SIPHON_STACK_STATE`. It holds the SSH hop's keys,
  written once by the `keys` service, an ssh config naming the hop
  `siphon-remote` (`/state/ssh/config`), the SQLite file
  (`/state/sqlite/shop.db`) and backups (`/state/backups`).
- `remote` forwards only to those two ports of its own loopback. The
  databases behind it share its network namespace and listen on loopback
  only, so they can be reached no other way.
- `stack/load NAME` loads `fixtures/<engine>/NAME.sql` through each
  container's own client, so it does not depend on siphon. It goes into
  `shop` on the sources, or into a database of its own for `app`; never into
  a destination's `shop` or a test's database. Dates in fixtures are fixed,
  never relative to now.
- Tests make databases and users of their own, named after the test, and
  only read the seeded `shop`.

`SIPHON_ENGINE=podman` uses Podman instead of Docker. `SIPHON_STACK` names
the compose project (`siphon-dev` by default), so two checkouts can each run
a stack.
