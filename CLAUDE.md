# CLAUDE.md

Guidance for working in this repository. siphon moves databases around:
transfer between databases, and backup and restore, for MariaDB, PostgreSQL
and SQLite. It is a Go library with a thin command line.

This file holds the rules, the layout and what crosses packages. What must
stay true of one package is in that package's doc comment (`go doc`); read it
before changing the package, and change it with the code. Both describe only
what is in the tree.

## Rules

- **Library first.** Every feature belongs to the library, which takes
  explicit values and returns typed results. It never reads configuration
  files and never prints. The command line is a thin caller.
- **All I/O goes through `toolkit.Runtime`** (`github.com/jlrickert/cli-toolkit`):
  its file methods instead of `os`, its stream instead of `os.Stdout`, its
  clock instead of `time.Now()`, so tests run in a sandbox. A package that
  must do otherwise says so in its doc comment.
- **Nothing database-related on the host.** No database server or client tool
  is installed or run on the development machine, and the stack publishes no
  port. Whatever talks to a database runs in the stack's `tools` container.
- **Everything is at its latest release**: Go, every module (indirect ones
  too), `mise.toml`, GitHub actions, container images. A version kept behind
  deliberately has the comment `older on purpose` on its line.
- **No user documentation yet.** No `docs/`, no usage examples, no roadmap:
  written-down behaviour gets preserved later as if it were promised. A
  feature is documented when the owner declares it stable.
- **Removed features stay removed**: scheduling, retention, per-surface
  policies, the connection map, named backup repositories, and siphon's own
  agent, vault, MCP server and SSH client. Git history is not a
  specification.

## Branches and commits

- Work on a topic branch off `main`, rebase it, and merge it with
  `git merge --ff-only`. There are no merge commits.
- Commit only when `mise run check` passes.
- Conventional commits (`feat:`, `fix:`, `refactor:`), subjects of at most 72
  characters.
- `next` and `restart` are earlier builds, kept to read. Nothing is merged
  from them or committed to them.

## Layout

| Path | Holds |
| --- | --- |
| `*.go` | The library, package `siphon`: `Client` with ping, inspect, query, execute, transfer, backup and restore. |
| `engine/` | The contracts between the library and an engine: targets and links, sessions and planners, the move model. No behaviour. |
| `archive/` | The backup format: a directory of compressed files, one per step, and a manifest; their encryption with age; and all compression. |
| `connect/` | The connector that goes to a target itself, straight or through an SSH host, and runs its password command. |
| `login/` | Logs in to a MariaDB or PostgreSQL server for a client that holds no password: `Serve` on a listener. |
| `engine/sqlite/` | SQLite: the Go driver, and the `sqlite3` shell to dump and load. |
| `engine/mariadb/` | MariaDB: the Go driver, and `mariadb-dump` into `mariadb`. |
| `engine/postgres/` | PostgreSQL: the pgx driver, and `pg_dump` and `psql` into `psql`. |
| `internal/enginekit/` | What the engines share: row filters as SQL, key ranges, running a statement. |
| `internal/{job,proc}/` | Running a plan's steps, and the client programs they name. |
| `internal/ssh/` | Hops through an SSH host with the installed ssh program, and the sockets client tools get. `internal/sshtest/` is such a host for tests. |
| `internal/{pool,scope}/` | A bounded worker pool; closing what an operation opened, in reverse. |
| `internal/{topo,sqlclass}/` | A deterministic topological sort; whether SQL plainly writes. |
| `internal/fakeengine/` | A whole engine for unit tests, server and file kinds, whose dump and load tools are real processes. |
| `internal/conformance/` | What every engine must do, run against each: on the fake engine as unit tests, on the real ones in the stack. |
| `internal/stacktest/` | What tests on the stack share: its servers, and databases of a test's own on them. |
| `cmd/siphon/` | The binary: builds the runtime and calls `cli.Run`. |
| `internal/cli/` | The commands: each binds its flags to an operation's request, calls it and prints the result. |
| `internal/ops/` | What the commands do: a request and a result type each, over the library and the configuration. |
| `internal/config/` | The configuration file: its tiers, checks, edits, and what a reference to a database resolves to. |
| `internal/configschema/` | Makes `schemas/siphon-config.json` from the types that read the file (`go generate ./internal/configschema`, after changing them). |
| `internal/opstest/` | What the tests of `ops` and `cli` share: a configuration in a sandbox, and the fake engines as MariaDB and SQLite. |
| `internal/outdated/` | The program behind `mise run outdated`. |
| `stack/`, `fixtures/<engine>/` | The development stack ([stack/README.md](stack/README.md)) and its data. `stack/e2e/` tests the commands on it, and that no password is left in the open. |
| `.siphon/config.yaml` | The stack's connections, by their names on its own network. |

## Commands

```sh
mise run check             # verify, and outdated: before every commit; needs the network
mise run verify            # build, lint (vet, golangci-lint, gofmt), unit tests with the race detector
go test ./internal/cli/ -run TestVersion -v   # one test
mise run stack && mise run seed   # start the development stack, load its data
mise run test:integration  # integration tests, in the tools container
stack/stack.sh run go test -race -tags integration -count=1 ./PACKAGE/...  # one package's
mise run siphon -- ARGS    # siphon in the tools container
```

CI runs `verify` and the integration tests, not `outdated`, so a release
elsewhere never fails a build.

## Testing

- `sandbox.NewSandbox(t, nil)` from cli-toolkit gives a jailed temporary
  directory and a test runtime (`sb.Runtime()`). Assertions use
  `github.com/stretchr/testify/require`.
- A command is tested through `cli.Run`, with standard output and standard
  error apart.
- What every engine shares is a case in `internal/conformance`, not a test of
  one engine. Its databases are named after the test and its package.
- A package whose tests run the fake engine's tools has a `TestMain` that calls
  `fakeengine.RunToolIfAsked()` first, and gives the client
  `fakeengine.LookPath`.
- Tests that need the stack carry `//go:build integration`.
