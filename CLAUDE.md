# CLAUDE.md

Guidance for working in this repository.

## State of the project

siphon moves databases around: transfer between databases, and backup and
restore, for MariaDB, PostgreSQL and SQLite. It is being rebuilt on the
`next` branch. So far there is the binary with `version`, the development
stack, the checks, and the contracts in `engine/`; **no feature is written
yet**. This file describes
only what exists in the tree. Update it when code lands, never ahead of it.

## Branches

- Work happens on a topic branch off `next`. Before it goes in it is rebased
  onto `next`, and it goes in with `git merge --ff-only`. There are no merge
  commits. The repository's own configuration says the same
  (`git config --local merge.ff only`, and `pull.ff only`); set it in a new
  clone.
- `main` moves only by fast-forward to `next`, when the owner says so.
- Commit only when the checks pass.

## The reference

`.worktrees/restart` is a worktree of the `restart` branch: an earlier build
of all of this, with transfer, backup, restore, SQL, an MCP server, a vault
and a password agent for all three engines. It is there to read.

- It is never changed, never merged and never pushed.
- Code is taken from it one deliberate piece at a time, into the design the
  rebuild has. What it does is not a specification, and neither is its
  layout.
- Its `CLAUDE.md` says what it holds and what had to stay true of each part.

## Rules

- **Library first.** Every feature belongs to the library, which takes
  explicit values and returns typed results. Library code never reads
  configuration files and never prints. The command line is a thin caller.
- **No user documentation yet.** There is no `docs/` directory on purpose.
  `docs/` is for stable features and nothing is stable. Do not add feature
  documentation, usage examples for unbuilt commands, or roadmap text to the
  README or anywhere else: written-down behaviour gets preserved later as if
  it were real. A feature is documented when the owner declares it stable.
- **Do not restore removed features.** Scheduling, retention, per-surface
  policies, the connection map and named backup repositories were removed
  deliberately. Git history is not a specification.
- **All I/O goes through `toolkit.Runtime`** (from
  `github.com/jlrickert/cli-toolkit`): its file methods instead of the `os`
  package, its stream instead of `os.Stdout`, its clock instead of
  `time.Now()`. This is what lets tests run in a sandbox.
- **Nothing database-related on the host.** No database server and no client
  tools are installed or run on the development machine, and the stack
  publishes no port. Everything that talks to a database runs in the stack's
  `tools` container.
- **Everything is at its latest release**: Go, every module in `go.mod`
  (indirect ones too), the tools in `mise.toml`, the GitHub actions and the
  container images. `mise run outdated` lists what is behind and is part of
  `mise run check`. A version that is behind deliberately carries the comment
  `older on purpose` on its line, which is how the stack's destination
  databases are marked.
- Conventional commits (`feat:`, `fix:`, `refactor:`), subjects of at most 72
  characters.

## Layout

| Path | Holds |
| --- | --- |
| `cmd/siphon/` | Binary entrypoint: builds the runtime and calls `cli.Run` with the version and the license text. |
| `cli/` | Cobra commands. `App` is what every command shares, made once per run. Currently `version` only. |
| `engine/` | The contracts the rest is built against, and no behaviour: `Kind` and `Caps`; `Target` (what config resolves, plain data); `Link`, `Login`, `ToolAccess` and `Connector`; `Hopper` and `Hop` (an SSH hop); `Engine`, `Session`, `Planner`; the move model (`Spec`, `DumpPlan`, `Step`, `Coverage`, `Loader`, `Notice`) and `Event`. |
| `internal/outdated/` | The program behind `mise run outdated`. A development tool, no part of siphon. |
| `stack/` | Development stack: compose file, forwarding-only sshd image, the `tools` image (Go and every engine's client tools), scripts. |
| `fixtures/<engine>/` | Seed SQL for the stack. Dates in it are fixed, never relative to now. |

## The contracts

Things to keep true about `engine/`:

- It imports nothing of siphon's and does no I/O. Engines are passed to the
  library; there is no registry.
- A `Target` is plain data: no functions, connections or open files. A
  `Link` is what is live.
- A password is never held outside the `Connector` that logs in.
  `engine.Password` is only for passwords given in configuration or the
  environment, and prints as `[password]` whatever the format. A
  `Secret` stays in the agent, which logs in itself; its links are
  `Preauthenticated`.
- A `Planner` is pure. What it needs to know about the source beyond the
  inventory, its session gathers as `Facts` first.
- Capabilities are declared once, in `Caps`, and requests are checked
  against them before anything is connected to.

## Commands

```sh
mise run check             # verify, and outdated
mise run verify            # build, lint (go vet + golangci-lint), unit tests with the race detector
mise run outdated          # what has a newer release
go test ./cli/ -run TestRun_Version -v   # one test
mise run stack             # build and start the development stack
mise run doctor            # the container engine, and the tools in the image
mise run seed              # load the base dataset into the sources
mise run test:integration  # integration tests, in the tools container
mise run shell             # a shell there, siphon built and completing
stack/stack.sh run CMD...  # one command there
mise run stack:down        # stop; stack:reset also removes its volumes
```

`check` needs the network, because `outdated` asks what has been released.
CI runs `verify`, which does not, so a release elsewhere never fails a build.

Things to keep true about the stack:

- No service has a `ports:` entry.
- The `tools` service is behind a compose profile: it is not started with
  the stack but run for one command, with the repository at `/src`.
- The `state` volume is mounted at `/state`, outside the source tree, and the
  tools container is told so in `SIPHON_STACK_STATE`. It holds the SSH hop's
  keys (written once by the `keys` service) and an ssh config naming the hop
  `siphon-remote`.
- `remote` is an sshd that only forwards to `localhost:3306` and
  `localhost:5432`. The databases behind it share its network namespace and
  listen on loopback only, so they can be reached no other way.
- Sources run the newest release of their engine and destinations an older
  supported one, so a move always crosses versions. The client tools in the
  `tools` image come from each project's own package repository, at the
  sources' release.
- The compose project is `siphon-dev` unless `SIPHON_STACK` names another.
  The reference's stack is `siphon`, so both can run.
- Fixtures go in through each database container's own client
  (`compose exec`).

## Testing

- `sandbox.NewSandbox(t, nil)` from cli-toolkit gives a jailed temp directory
  and a test runtime. Use `sb.Runtime()`.
- Assertions use `github.com/stretchr/testify/require`.
- A command is tested through `cli.Run`, with standard output and standard
  error apart (`run` in `cli/cli_test.go`).
- Tests that need the stack carry `//go:build integration` and run in the
  tools container.
