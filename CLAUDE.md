# CLAUDE.md

Guidance for working in this repository.

## State of the project

siphon moves databases around: transfer between databases, and backup and
restore, for MariaDB, PostgreSQL and SQLite. It is being rebuilt on the
`next` branch. So far there is the development stack, the checks, the
contracts in `engine/`, reading the configuration (`config/`), SSH hops
(`transport/`), the vault, the login proxy and the password agent
(`secret/`, `login/`, `agent/`), the library's core (ping, inspect, query,
transfer, backup and restore), proven on a fake engine and run by the
SQLite engine (`engine/sqlite/`), the MariaDB engine (`engine/mariadb/`)
and the PostgreSQL engine (`engine/postgres/`), the operations over all of
it (`ops/`), the command line, every command of it (`cli/`), the MCP
server (`mcp/`, `siphon mcp`), and the development stack wired to all of
it: its connections (`.siphon/config.yaml`), a vault seed
(`stack/seedvault`) and an end-to-end test through the agent
(`stack/e2e`). This file describes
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
| `cli/` | Cobra commands over `ops`: `App` (made once per run, `Option`s for tests), `Console` (streams, whether a person is there, a secret read without echo), `bindRequest` (a command's flags from its ops request), `finish` (text, or the envelope with `--json`), `view` (the live line: steps, and waits for the agent), completions, `agent start`'s detaching, and `mcp` (`cmd_mcp.go`), which serves package `mcp` on the runtime's streams. |
| `mcp/` | The MCP server (`github.com/modelcontextprotocol/go-sdk`): `NewServer(ops, Options)` and `Serve` (one JSON-RPC message a line on a reader and a writer). `tools.go` is the tool table (`newTool`: input, the ops request less its excluded keys; output, the ops result), `schema.go` derives both schemas from the Go types, `progress.go` turns ops events and agent waits into progress notifications. |
| `engine/` | The contracts the rest is built against, and no behaviour: `Kind` and `Caps`; `Target` (what config resolves, plain data); `Link`, `Login`, `ToolAccess` and `Connector`; `Hopper` and `Hop` (an SSH hop); `Engine`, `Session`, `Planner`; the move model (`Spec`, `DumpPlan`, `Step`, `Coverage`, `Loader`, `Notice`) and `Event`. |
| `config/` | The configuration file (`Config`, `ConnectionConfig`, `SSHConfig`, `TableGroup`, `Profile`), strict parsing (`ParseConfig`, `DecodeStrict`, `retiredKeys`), merging (`MergeConfig`), validation (`Validate`, problems as `*Error`), `Service` (tiers, `ProjectRoot`, `EditTier`, the backup directory and backup references), `UpdateConfig` (keeps comments), and `Resolver`, which turns a reference into an `engine.Target`. |
| `transport/` | SSH hops: `New(rt, Options)` is the `engine.Hopper`. The ssh program's carrier (`program_unix.go`, and `mux_unix.go`, the client side of OpenSSH's multiplexing protocol), siphon's own client (`builtin.go`, its connections in `channelconn.go`), what it reads from ssh configuration (`ResolveSSH`, `sshconfig.go`), tool sockets (`relay.go`), and socket directories (`sockdir.go`). |
| `internal/sshtest/` | An SSH host in the test's own process that only forwards, to the addresses it permits, and an echo server to forward to. |
| `secret/` | The vault, format 2: entries (`Entry`: a password, the `Binding` it may be used for, and a `Policy`) under one passphrase, as bytes in and out (argon2id, XChaCha20-Poly1305). No file I/O. |
| `login/` | Logs in to a server for a client that holds no password: the PostgreSQL and MariaDB handshakes, and `Serve`, which serves them on a listener. |
| `agent/` | The password agent: `Keyring` (the unlocked vault), `Decide` (the policy), a queue of requests waiting, sessions served with `login`, the audit log, and the HTTP protocol on its socket. `Client` is the other side. `DefaultApprover` asks with a dialog on a Mac and at the agent's terminal. |
| `siphon.go`, `inspect.go`, `query.go`, `transfer.go`, `selection.go`, `database.go`, `errors.go` | The library (package `siphon`): `New(Options)` gives a `Client` with `Ping`, `Inspect`, `Query` and `PrepareTransfer`, which returns a `*Job` (`Steps`, `Notices`, `Pending`, `Recovery`, a `RecoveryPlan`) to `Run` once and `Close`. Requests are sum types (`Destination` is `ToDatabase` or `ToFile`; `Selection` is `Objects` or `Only`); `Rows` filters rows, of every table or of those its maps name (`Limits`, `Windows`, `TimeColumns`, `Where`), whose own value replaces the one for all. Errors are `*OpError` around sentinels (`ErrNoSuchDatabase`, `ErrReadOnly`, `ErrSameDatabase`, ...); a run that fails wraps `ErrTransferFailed` and a `*Failure`. |
| `backup.go`, `restore.go`, `units.go`, `plan.go` | Backups in the library: `PrepareBackup` (a `*BackupJob`), `PrepareRestore` (a `*RestoreJob`), `VerifyBackup`, `ListBackups`, `ExtractBackup`, and a transfer's recovery backup (`prepareRecovery`, over the destination's own link). `unitSink` and `unitSource` are the `job.Sink` and `job.Source` of a backup's files; `restoreUnits` is what a restore's `Selection` keeps. `plan.go` reads a source for a transfer and a backup alike (`openSource`, `planSource`). |
| `guard.go` | `Guard`, a caller's say over the tables a move takes (the `Guard` of a transfer, backup or restore request). The patterns a selection takes are exported as `Patterns` (`CompilePatterns`, `Match`), so a guard's rules can match as a selection does. |
| `archive/` | The backup format: `Manifest` (format 2) and its `Unit`s with their `engine.Coverage`, `Create`, `CreateUnit`, `WriteManifest`, `ReadManifest`, `OpenUnit`, `Verify`, `List`, `Extract`, and `Compression`, the one place siphon compresses (a dump into a `.gz` or `.zst` file too). |
| `engine/sqlite/` | The SQLite engine (`New()`): a session on the file through `modernc.org/sqlite` (`sqlite.go`), one statement at a time by SQLite's own rule (`countStatements`, `query.go`), and the pure planner over the `sqlite3` shell (`planner.go`), with `Facts` gathered first. |
| `engine/filter.go`, `chunk.go`, `excerpt.go` | Helpers engines share: `RowFilter.Render` and `SelectTail` (a `Rows` filter as SQL in an engine's `FilterSyntax`), `SplitRange` (key ranges for chunks, at most `MaxChunks`), `Excerpt` (a tool's error cut down). |
| `engine/postgres/` | The PostgreSQL engine (`New()`): `Session` on pgx over a link (`postgres.go`, `session.go`), `Facts` (`facts.go`), the pure `Planner` (`plan.go`: pg_dump and psql calls, `Loader`, `ReduceError`) and its stream rewrites (`dump.go`: `fixHeader`, `keepDrops`, `uncheckKeys`, `keepSearchPath`; `outside.go`: `keyGuard`). |
| `proc/` | Running client programs: `Find` (a target's override, else the injected `LookFunc`; by the tool's name, then its aliases), `Prepare` (a `ToolCall` with `{file:...}` refs made paths), `Pipe.Run` (source into sink, through an optional rewrite, counting bytes), `Output`, `ToolError` (program, exit, stderr tail). |
| `connect/` | `Direct(rt, hopper)`: the connector that dials a target itself, over TCP, a unix socket, or an SSH hop, and runs a `password_command` (once per connector, by its argv). It refuses an agent `Secret` (`ErrNeedsAgent`). |
| `internal/job/` | Runs a plan's steps (`Run`): parallel groups on a pool, largest first, a failed table's later steps skipped, cleanups always run, progress events on the runtime's clock, plan files written private. |
| `internal/scope/` | `Scope`: what an operation opened, closed in reverse once; `MakePrivateDir`. |
| `internal/pool/`, `internal/topo/`, `internal/sqlclass/`, `internal/format/` | A bounded worker pool; a deterministic topological sort; whether SQL plainly writes; query results as a table, CSV or JSON (`columns` and `rows`). |
| `internal/fakeengine/` | A complete engine for unit tests, server (`StartServer`) and file (`Options{Files: true}`) kinds, whose dump and load tools are real processes: the test binary run again (`RunToolIfAsked`, `LookPath`). `Shop()` is the stack's dataset. |
| `internal/conformance/` | The cases every engine must pass (`Run(t, Harness)`), run on the fake engine as unit tests. |
| `ops/` | One request and result type per operation (`PingRequest`, `TransferRequest`, `SecretSetRequest`, ...), each run by a method of `Ops` with an `Invocation` (the caller's command line, whether it may write, who can be asked, what is shown while it runs). Resolving references, default ports, default names, the recovery backup, the write policy, profiles (`Overlay`), the connector per target (direct, or the agent's sessions), typed errors with a `Code`, and the versioned JSON `Envelope`. |
| `internal/configschema/` | Makes `schemas/siphon-config.json` from config's types and `ops.TransferRequest` (`go generate ./internal/configschema`). A development tool. |
| `schemas/` | The configuration file's JSON schema, generated. |
| `internal/outdated/` | The program behind `mise run outdated`. A development tool, no part of siphon. |
| `stack/` | Development stack: compose file, forwarding-only sshd image, the `tools` image (Go and every engine's client tools), scripts (`stack.sh`, `load`, `doctor`, `shell`). |
| `stack/seedvault/` | The stack's own tool (`mise run seed:vault`): keeps the stack's passwords for the `*-vault` connections in the stack's vault, through `ops.SecretSet`. Not part of siphon. |
| `stack/e2e/` | The end-to-end test (`e2e_integration_test.go`): the command line and an agent of the test's own on the stack, checking that the password is in no process, file under `/tmp` or output. No code of its own. |
| `.siphon/config.yaml` | The development stack's connections, by service name on its network, with paths in its state volume (`/state`), and `backup_dir: /state/backups`. |
| `engine/mariadb/` | The MariaDB engine: `New()` (`Caps`, `ToolAliases`, `ToolWarnings`), the session over a link (`session.go`), `Facts` (`facts.go`), the pure `Planner` (`plan.go`) and `StripDefiner` (`definer.go`). |
| `fixtures/<engine>/` | Seed SQL for the stack, and the fixtures tests load into databases of their own (`objects`, `edge`, `large` for every engine, and MariaDB's `app`), which `stack/load` also loads into the stack's sources. Dates in it are fixed, never relative to now. |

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

## The library

Things to keep true about the package `siphon` and what it runs on:

- A request is checked whole, against the engine's `Caps` and the targets'
  policies, before anything is connected to: an unknown engine, a database
  a target may not use, a write on a read-only target, a lock, snapshot,
  chunk size or definer the engine cannot do, a move onto itself
  (`sameDatabase`, and `samePath` for files: a dump into the source's own
  file is `ErrSameDatabase`, as opening it for writing would empty it). Callers fill defaults from `Caps` (a `ChunkRows` on an
  engine without `ParallelData` is refused, not ignored).
- A `Guard` is asked once, while preparing, about every table anything of
  which moves (its definition, rows or triggers), after the selection is
  resolved and before anything is planned or a destination opened. A unit
  of a backup that names no table counts as all of them. A table is given
  with its `Parents` (`engine.Table.Parents`, every table it is a partition
  or child of, however far up), which the manifest keeps for a restore.
- `PrepareTransfer` writes nothing: no database, file or directory is made.
  What `Run` will make first is in `Job.Pending`. A missing database is
  `ErrNoSuchDatabase` unless the request says `CreateDatabase` (made like
  the source) or the engine is a file engine; preparing never opens a
  missing file, because a file engine makes one when it opens it. For the
  same reason a file that is read (by ping, inspect, query or as a
  transfer's source) must exist first: `prepareSource` and `requireFile`
  make a missing one `ErrNoSuchDatabase`. A destination server named
  without a database takes the source's name.
- Whether a destination database exists is asked of its server over a
  link with no tools, closed at once (`lookForDatabase`). Only a request
  with `CreateDatabase` asks for the server with tools, and only when the
  database is missing is that kept, to make it.
- `Client.CreateDatabase` and `Client.DropDatabase` change which databases a
  server has, and nothing else: a drop keeps no copy, which is the caller's
  to take first. Both ask the server for its list and go by the exact name,
  so the server's own databases, never listed, are `ErrNoSuchDatabase`; the
  engines refuse them too. A drop puts nobody out who is connected.
- A `Job` runs once (`ErrJobUsed`). Read-only for a query rests on the
  server's read-only transaction; `sqlclass` only turns away what plainly
  writes before connecting.
- Tools are found through `Options.LookPath` and the target's `Tools`
  overrides, never `exec.LookPath` directly. An engine whose programs go by
  other names too implements the optional `siphon.ToolAliaser`
  (`ToolAliases(tool)`); `findTool` tries them after the canonical name. A tool that is missing is a
  notice when preparing and `ErrToolNotFound` when running.
- Passwords reach tools only in files the plan names (`{file:...}`),
  written 0600 in a private directory; never in arguments or environment.
- When the source of a pipe fails, the sink is killed before anything else,
  so a half-written load is never committed. Cleanups run after a failure
  and after cancellation. With `ContinueOnError` the other tables go on and
  every failure is in `*Failure`.
- A dump into a file that fails is removed, unless `ContinueOnError`.
- The library never prints and reads no configuration: `connect.Direct`
  reads only what the target names (a `password_command`). It runs a
  password command once for its life and keeps what it printed, by argv
  (a failure is not kept), so callers make one connector per command run.

## SQLite

A SQLite database is a file: no server, user, password or SSH host. The
Go driver is `modernc.org/sqlite`; `sqlite3` is both the dump tool and the
load tool. Things to keep true about `engine/sqlite/`:

- `Caps`: `Snapshot` and `CreateDatabase`, nothing else. No `Lock` (the
  shell can lock no table), no `ParallelData` (one writer), no definers.
- `Open` uses `link.Tools().Path`, a host path: the driver opens the file
  itself, an exception to the runtime rule like the socket directories of
  SSH and tools. It opens it `mode=rwc`, so the first touch of a missing
  file makes an empty database: that is how a missing destination is made,
  when the move runs and never while it is prepared. The library makes sure
  a file it only reads exists.
- A read-only query runs on a connection of its own to the file opened
  `mode=ro` with `query_only` on and an authorizer that denies ATTACH and
  DETACH, so it can neither write nor reach another file (`VACUUM INTO`
  included). Several statements in one query are refused, counted by the
  state machine of `sqlite3_complete` (a trigger's body holds semicolons).
- Every shell is run with `-init` of an empty plan file, so the user's
  `~/.sqliterc` (which the shell finds through the password database, not
  `$HOME`) cannot change a dump or a load, and with `-safe` and `.timeout`.
  A dump is the shell run `-readonly` on the source with one argument per
  command, printing SQL wrapped in `BEGIN`/`COMMIT` with foreign keys off.
- Phases: `clear`, `schema`, `data`, `indexes`, `views`, `triggers`. Views
  come before triggers so that a trigger on a view (INSTEAD OF) finds it;
  triggers after the rows so they do not fire while they load. A `clear`
  reads nothing: it is a `Prologue` (`PRAGMA foreign_keys=OFF` and the
  `DELETE`), so clearing a parent never cascades into a child left out.
- Definitions are read from `sqlite_master` by exact name, not with
  `.schema`, whose argument is a LIKE pattern. Rows are printed by
  `.mode insert` with headers on, so each INSERT names its columns.
- A snapshot is the same commands in one shell, after a `BEGIN` on the
  source, as one step covering everything.
- An AUTOINCREMENT counter (`sqlite_sequence`, known from `Facts`) moves
  with the rows and is never moved back: `max` of the source's and the
  destination's.
- Notices: `triggers-fire` when only rows move into tables whose source has
  triggers (SQLite cannot turn them off), `virtual-tables` when virtual
  tables or the tables they keep their content in are selected.
- Known losses, both the shell's: text is cut at a NUL character, and a
  definition loses its carriage returns (the shell would print them as `^M`).

## MariaDB

`engine/mariadb` runs `mariadb-dump` into `mariadb` (once `mysqldump` and
`mysql`, its `ToolAliases`). Things to keep true:

- The Go driver dials every connection through the link, with no TLS.
  Over an agent session (`Login.Preauthenticated`) it sends the link's user
  and no password.
- A tool that logs in itself reads one option file, a plan file given with
  `--defaults-file` first on its command line, and none of the user's. The
  password goes there, never into `MYSQL_PWD` (given only that, clients
  take the login for one without a password and stop verifying TLS). The
  file also has `loose-ssl-verify-server-cert=OFF`: TLS is used when the
  server offers it, unverified. A tool on an agent session's socket gets
  `--no-defaults --skip-ssl` and no file at all.
- Every dump starts from `--skip-opt` and names each behaviour it wants.
  Some defaults are outside that group and on: every step names
  `--triggers` or `--skip-triggers`, and every step with rows
  `--no-autocommit` or `--skip-no-autocommit`.
- Phases: `clear` (rows replaced: `TRUNCATE`), `schema`, `data`,
  `triggers`, `routines`, `events`, `views`, or one `snapshot`. Triggers
  follow the rows so they do not fire while rows load; views are last
  because they may call routines. Only data steps are `Parallel`.
- Routines and events are dumped all together, and their `DROP`
  statements are written only with `--add-drop-table`. A snapshot of
  triggers, routines or events without tables has `--no-create-info
  --no-data` and names only the tables of its triggers: naming none dumps
  every table, and with `--triggers` every table's triggers.
- One step holds every view, and the dump first creates a stand-in for
  each, so views that use each other load in any order. Its `Cleanup`
  (`dropStandIns`) drops the views still a stand-in after a load that
  stopped part way.
- The planner is pure; what it knows beyond the inventory comes from
  `Facts`: the key range of each table it splits (a key beyond a signed
  64-bit integer is `Unsplit`, and the table moves whole with a
  `not-chunked` notice), the functions called by views that move without
  routines (`functions-missing`), and, for rows only, the tables that have
  triggers, which fire at the destination (`triggers-fire`).
- A table with more estimated rows than `ChunkRows` and a single integer
  primary key is split into key ranges, the first and last open-ended.
  Chunks run with `--skip-no-autocommit`; a table in one piece with
  `--no-autocommit`. The first chunk of a split table loads alone, before
  the other data steps: a server that finds a table empty (the dump turns
  unique and foreign key checks off) loads it in bulk under a table lock,
  and chunks that all find it empty deadlock.
- The load client gets `--comments`, or it drops the comments in routine
  and trigger bodies before the server sees them.
- `StripDefiner` (the `strip-definer` rewrite, unless `KeepDefiner`)
  rewrites only lines that start with `CREATE` or `/*!`: the word also
  occurs in data and in routine bodies.
- `ReduceError` keeps the client's `ERROR` lines and drops the statement
  it quotes, rows included.
- `ToolWarnings(toolVersion, serverVersion)` (in `tools.go`) gives a
  notice when the dump tool's `--version` is of the other family (MySQL's
  against MariaDB, or the other way round) or of an older release than the
  server's `VERSION()`. A MariaDB tool's release is the one after "from" or
  "Distrib", not its client numbering. Nothing calls it yet: it is an
  optional method of the engine, and no contract asks for it.
- Read-only queries run in a READ ONLY transaction on a session set READ
  ONLY, and the connection is set back (or dropped) before it is pooled.
- `CreateDatabase` asks for the source's character set and collation and,
  when the server has not got them, asks again without and says so in a
  notice (`charset-not-kept`, `collation-not-kept`). It does not look the
  names up first: 11.x lists `utf8mb4_uca1400_ai_ci` in no `COLLATIONS`
  row.

## Backups

A backup is a directory (`archive/`): `units/NNNN-phase-table.sql.zst`, one
file per step of the plan that read the source, and `manifest.json`, which
lists them in the order they are restored, with each file's size and
SHA-256 as stored, what it covers (`engine.Coverage`), its `Cleanup`, and
the source's engine, server version and database, its tables, and its row
filters when it is partial. Things to keep true:

- The manifest is written last, whole (`AtomicWriteFile`). A directory
  without one is not a backup (`ErrNotBackup`), and `List` leaves it out.
  A backup that fails, is interrupted or cannot write its manifest is
  removed (`ErrBackupFailed`, with the `*Failure` when steps failed).
- A backup is written only into a directory that does not exist
  (`ErrBackupExists`): refused when preparing, and `archive.Create` makes it
  without parents so two runs cannot share one. Preparing makes nothing;
  the directory is 0700 and its files 0600.
- `PrepareRestore` reads the manifest and verifies every file before it
  connects to anything (`ErrCorrupt`), and refuses a destination that holds
  any table, view, routine or event unless `Force` (`ErrNotEmpty`). A
  server target without a database takes the backup's. `RestoreJob.Run`
  verifies every file again before it makes or loads anything, since a dry
  run or an approval may come between preparing and running.
- Restoring part of a backup keeps the units whose coverage names the
  tables chosen; views, routines and events are each one unit, kept whole or
  not at all, and when tables are named only when asked for (`IncludeYes`).
  A restore's `Only` keeps the units of those kinds. A backup with a
  `CoverAll` unit (a snapshot, PostgreSQL's definitions) is restored whole
  or not at all (`ErrRestoreWhole`).
- Paths in a manifest are data. `ReadManifest` refuses any unit file that
  is not inside `units/`, named twice, or covers an unknown kind, and
  opening a unit refuses one that leads out of the backup through a link or
  is not a regular file. A format other than 2 is refused, not read.
- Unit files are read as streams through `rt.HostPath` and the `os`
  package: the runtime reads a file only whole, and a unit can exceed
  memory. That is the exception to the runtime rule; everything else in
  `archive` goes through the runtime.
- Definers are stripped when the backup is taken (unless `KeepDefiner`),
  not when it is restored. A step's prologue and rewrite go into its file,
  so a restore only loads files.
- A backup that lacks objects or rows of its source is marked `Partial`,
  with its filters, and a restore of it says so (`backup-partial`), and
  that the backup is of a newer server when it is (`older-server`).
- Compression is `archive.Compression` and nothing else: unit files, and a
  transfer into a `.gz` or `.zst` file (`ForFile`).
- A transfer with `RecoveryDir` backs up first what its destination would
  lose: the tables and views of the same names with their triggers, and its
  routines or events when those are replaced. It reads over the link the
  transfer already opened to the destination, so an agent is not asked
  again, and it strips definers like any backup. It is skipped, and its
  directory not looked at, when there is nothing to lose (`recovers`, and
  `Job.Recovery` nil): the destination holds none of them or is missing,
  is a file, or rows are only appended. A recovery backup that fails stops
  the transfer before anything is written. `Job.Recovery` is a
  `RecoveryPlan`, a description for a dry run; the `BackupJob` behind it
  is in an unexported field, run only by the transfer, on its connections.
- Backups are not named here: the caller gives the directory.

## PostgreSQL

`engine/postgres` is the engine for PostgreSQL. Things to keep true:

- A session dials only through its link and looks no name up (pgx's
  `DialFunc` and `LookupFunc`). Its settings are parsed from a string that
  names every key the `PG*` environment, `~/.pgpass` or a service file
  could set (`connString`), so none of them changes where or how it logs
  in. A server without a database is its `postgres` database, which
  `Databases` never lists, nor templates.
- A `Preauthenticated` link (an agent session) logs in as any user, with
  no password and no TLS. Otherwise TLS is asked for only when the link's
  first connection is TCP, unverified, and a server without it is spoken
  to in the clear on a new connection (libpq's `sslmode=prefer`, what psql
  does). A unix socket or an SSH channel carries no TLS, as for the tools.
- `Query` runs one statement in the extended protocol, which refuses
  several, and gives values as the server writes them in text. Read-only
  is a `READ ONLY` transaction, rolled back, and a session already in a
  transaction is refused it (`BEGIN` there only warns).
- `CreateDatabase` takes the server's encoding and locale, and says where
  they differ from the source's (`charset-not-kept`, `collation-not-kept`).
- `Caps.Lock` is false: pg_dump reads one state of a table without
  blocking writers, so a lock would change nothing and is refused.
- The planner is pure; `Session.Facts` gathers what it needs: what a move
  with `Others` leaves out, key ranges, generated columns, owned
  sequences, foreign keys between the chosen tables and from them to
  others, and their triggers.
- Phases: `drop`, `pre-data`, `data`, `post-data` (and `clear`,
  `snapshot`). The definitions are one `pg_dump` per section for the whole
  selection (`Covers` `CoverAll`): only pg_dump knows an order they load
  in. So is a snapshot, and the `clear` step, one `TRUNCATE` of every
  table, as tables tied by foreign keys must be emptied together.
- `drop` is a `--schema-only --clean --if-exists` dump cut after its
  removals (`keepDrops`), which writes `\unrestrict` for the dump's
  `\restrict`. Everything goes before anything is created. Nothing is
  dropped with `CASCADE`: a table something left out depends on fails the
  step, and `ReduceError` swaps the server's CASCADE hint for a data-only
  move.
- pg_dump only picks tables. With `Others` a dump is the whole database
  less `--exclude-table` for each table and view left out
  (`Facts.Excluded`); without, a `--table` per table and view, and the
  types, functions and tables they need are not taken: such a move goes
  into a database that has them (`Harness.TablesAlone`). Triggers go with
  their tables, so triggers alone are refused. `only routines` is the
  database less every table and view, and drops what it replaces like any
  move: it fails where a trigger or view of a table left out uses one of
  the functions.
- pg_dump cannot filter rows. A filtered or chunked table is read by
  `psql`: a `COPY … FROM stdin` line, the rows of
  `COPY (SELECT … FROM ONLY …) TO STDOUT` without generated columns, the
  end marker, then `setval` for its owned sequences (first chunk only),
  with `PGDATESTYLE`, `PGTZ` and `PGOPTIONS` fixed as pg_dump fixes them.
  That psql session is read-only on the server (`SET SESSION
  CHARACTERISTICS ... READ ONLY` first, and in `PGOPTIONS`), and the rows'
  `COPY`, which holds the raw `Where`, goes in the extended protocol
  (`\bind`, psql 16 and later), so a `Where` cannot add statements that
  switch the session back and write.
- When rows are filtered, `post-data` adds foreign keys `NOT VALID`
  (`uncheckKeys`), with a notice (`keys-not-valid`).
- A foreign key from a table that moves to one that does not
  (`Facts.Outside`) must not fail `post-data`, whose one transaction holds
  the primary keys and indexes too. The step's rewrite, or a snapshot's,
  puts its statement in a `DO` block (`keyGuard`), so the destination
  decides: the key is left out where it has no table that fits, and added
  `NOT VALID` where the rows do not. The notice is `keys-outside`. The
  rewrite's name carries the keys (`guarding`). Keys between tables that
  move are not guarded: one that fails is an error.
- Rows alone (no structure) load into the destination's tables with its
  keys and triggers in force: serial, in foreign-key order
  (`internal/topo`, a circle keeps the given order with a notice), never
  chunked, and a notice when the source has triggers on them
  (`triggers-fire`); only a superuser could turn them off. Their pg_dump
  steps keep the destination's search path (`keepSearchPath`), by which
  a trigger's function finds what it uses.
- Every load is `psql --single-transaction` with `ON_ERROR_STOP`, so a
  failed step leaves nothing of itself.
- A password is in a `PGPASSFILE` written as a plan file (empty when there
  is none, so `~/.pgpass` is not read); an agent session gets no file.
  Every call has `--no-password`, and `PGPASSWORD` and `PGHOSTADDR`
  emptied, so the environment cannot log a tool in otherwise or send it
  elsewhere.
- pg_dump 17 and later write `SET transaction_timeout`, which older
  servers reject; every rewrite replaces it, at the top of a dump only,
  with a statement that checks the server's version (`fixHeader`).
  `\restrict` lines need `psql` 17.6 or later to load.
- Owners and privileges are left out unless `KeepDefiner`.
- A socket for the tools is named `.s.PGSQL.<port>` (`ToolSocket`); the
  tools are given its directory as their host.

## Configuration

Tiers, most specific last: user (`~/.config/siphon/config.yaml`), project
(`.siphon/config.yaml` in `ProjectRoot`, the nearest of the working
directory and its parents that holds `.siphon/`), local
(`.siphon/config.local.yaml`), then `SIPHON_DEFAULT_CONNECTION`. Relative
paths in the configuration are taken from the project root. Things to keep
true about `config/`:

- A file that is missing is skipped; one that cannot be parsed is an error,
  not a tier left out. The merged result is validated when it is loaded
  (`Service.Config`), and `EditTier` writes nothing that would not load.
- Unknown keys are found by walking the YAML nodes against the Go types
  (`walk`), never by reading the decoder's error text. Each comes with its
  line and dotted path; keys earlier versions read (`retiredKeys`) say what
  to do, among them `repos`, `default_repo`, `connection_map`, `policies`,
  `schedules` and `retention`. Those features are not coming back.
- Scalars are pointers, so a key that is absent and one set to its zero
  value stay apart when tiers merge.
- A connection's address is a url or the fields `engine`, `host`, `port`,
  `socket`, `path`, `user`, `database`, never both in one file; where the
  database is (`host`/`port`, `socket` or `path`) is one of three. Its
  password is one of `password`, `password_env`, `password_command`,
  `secret`. Each union merges as a unit (`mergeConnection`): a local tier's
  secret replaces a user tier's `password_env`, a socket replaces a host,
  and fields over a url are merged over what the url says.
- What one file can be faulted for is checked when it is parsed, with lines
  (`fileProblems`); whether a connection is complete only on the merged
  configuration (`Validate`). Both are one function, `problems`, and
  neither reads the environment.
- `Resolver.Resolve` is pure: the environment only through `Getenv`, no
  program run, no agent asked, no file read. `password_env` becomes an
  `engine.Password` (an unset variable is an error), `password_command` an
  `engine.Command`, `secret` an `engine.Secret`. A connection that does not
  validate is refused there too.
- A URL never carries a password, takes no parameters, and no error quotes
  one (`redactURL`). Schemes: `mariadb`, `postgres`, `postgresql`, `sqlite`.
- A database's name, however it is given (`NAME:DATABASE`, a URL's path,
  the `database` field), is never empty and holds no `/`, `\`, `:` or NUL
  (`checkDatabaseName`): a backup's file name holds it.
- A sqlite connection is a file: it takes no password of any form, no
  `databases`, no `database`, user, host, port, socket or ssh, and a
  password given from outside (`RefOptions.PasswordEnv`) is refused for it.
- `Target.Port` is 0 when not given: the engine's default is the caller's
  to fill in. config knows `engine.Kind` and nothing else of an engine. An
  address with neither host nor socket is `localhost`, on the machine or as
  the SSH host sees it.
- Hosts and users of an SSH route that start with `-` are refused, and the
  route's client is always set (`auto` when not given).
- Transfer profiles are kept as written (`Profile`, a `yaml.Node`); whoever
  owns the transfer request decodes them with `Profile.Decode`, which
  refuses unknown keys the same way.
- config imports no operation package and no backup format: backup naming
  is not here, only `backup_dir` (`Service.BackupRoot`, by default
  `backups` under siphon's data directory) and backup references
  (`Service.BackupDir`: a name in that directory, or a path when it has a
  separator or a leading `~`, `IsBackupPath`).
- `UpdateConfig` and `EditTier` keep comments, key order and the style of
  values that did not change (`syncNode`). A new file is written 0600, an
  existing one keeps its mode.
- Every field of the file has a `jsonschema` tag, its description in
  `schemas/siphon-config.json`. A change to the file's types is followed by
  `go generate ./internal/configschema`; a test fails until it is.

## SSH hops

`transport.New(rt, Options)` opens an `engine.Hop`: a way to one host and
port as an SSH host sees it. Things to keep true:

- Two carriers. `SSHRoute.Client` `ssh` always runs the installed ssh
  program, `builtin` always uses siphon's own client, and `auto` (the
  default) runs the program when there is one on the runtime's PATH, so
  everything in the user's ssh configuration works, and siphon's own client
  only when there is none.
- The program carrier is one master connection per hop:
  `ssh -N -M -S <private dir>/ctl -o ControlPersist=no -o ClearAllForwardings=yes ... -- host`.
  Open waits for its control socket, which ssh creates only once it is
  logged in. Each `Dial` speaks OpenSSH's multiplexing protocol on that
  socket (`MUX_C_NEW_STDIO_FWD`, what `ssh -W` asks a master) and hands the
  master one end of a socket pair; the other end is the connection. So
  there is no program per connection, the connection has deadlines, and a
  refused forward is an error of `Dial` itself (`ErrRefused`).
- The master's end of the pair is closed only after the master has
  answered. A socket whose last descriptor is in flight can be reclaimed by
  the kernel (macOS does), and the master then reads an end of stream from a
  forward nobody closed.
- A refusal is reported in the SSH host's words: the program carrier waits
  (boundedly, `reportWait`) for the master's own line about it, which
  reaches siphon through a pipe and can lag the answer. A failed start is
  reported once the program has exited, when its error output is whole.
- Nothing weakens host key checking. The program is given no
  `StrictHostKeyChecking`; whatever the user's configuration says stands.
  Siphon's own client fails an unknown or changed key with its fingerprint
  and, for an unknown one, the `known_hosts` line to add; it never asks,
  never writes `known_hosts`, and never uses `InsecureIgnoreHostKey`.
- The program runs with `BatchMode=yes` unless `Options.Interactive`, so it
  never prompts when nobody is there. Siphon's own client asks
  `Options.Passphrase` for an encrypted key only when `Interactive`. Keys
  come from the agent (`SSH_AUTH_SOCK`), then identity files.
- `ResolveSSH` reads `HostName`, `Port`, `User`, `IdentityFile`,
  `IdentitiesOnly`, `UserKnownHostsFile` and `StrictHostKeyChecking yes|ask`
  for siphon's own client. Any other key that changes how the host is
  reached or trusted (the `unsupported` list, `Match`, `%` tokens) is
  `ErrNeedsSSHProgram`, never ignored. In `auto` that only matters when there
  is no ssh program, and the error says so too (`ErrNoSSHProgram`).
- The SSH host is always passed after `--`, and hosts or users starting
  with `-` are refused, so configuration cannot inject ssh options. Paths in
  the route are the runtime's and are given to ssh as host paths.
- The far host is never looked up locally: it belongs to the SSH host.
- No TCP port is ever opened locally. A tool socket (`Hop.ToolSocket`) is a
  unix socket siphon serves in a new 0700 directory under `Options.TempDir`
  (default `/tmp`, short enough for socket paths), whatever the carrier;
  each connection to it is carried like one from `Dial`, and the end of one
  direction is passed on without ending the other.
- A connection behaves the same whichever carrier carries it. Siphon's own
  client's `Dial` returns the channel behind two `net.Pipe`s, one per
  direction (`channelConn`): an SSH channel has no deadlines, and drivers
  set them, and with a pipe for each direction `CloseWrite` passes the end
  on and still reads the answer, as the program carrier's socket does.
  Nothing that cannot half-close is closed whole by `CloseWrite`.
- Unless `Options.Interactive`, the master runs in a process group of its
  own, so an interrupt at the terminal does not end it before siphon has
  cancelled and cleaned up through the hop; only `Close` ends it. When
  interactive it stays in siphon's group, where it can prompt.
- Socket directories are made with the `os` package and the SSH host is
  dialed with `net`: the sanctioned exception to the runtime rule, since ssh
  and client tools need real, short host paths. Keys, `known_hosts` and ssh
  configuration are read through the runtime.
- `Close` closes the tool sockets and every connection handed out, ends the
  master (SIGTERM, then kill) and removes the directories. It may be called
  more than once.
- The program carrier and tool sockets need unix sockets (`//go:build
  unix`); elsewhere `auto` is siphon's own client and `ToolSocket` refuses.

## Passwords and the agent

An AI that runs siphon must never see a password. Passwords are decrypted
only in the agent's memory, and like ssh-agent it is unlocked once. For a
command it serves a session: a unix socket whose every connection the agent
has logged in to the database itself. Things to keep true:

- An entry is bound (`secret.Binding`) to one address: engine, host and
  port (or socket), user, and SSH host, port, user and ssh configuration
  file. A request whose target is not that address (`Binding.Matches`,
  after the port is filled in) is refused with `CodeNotBound` and how to
  bind again (`siphon secret set NAME --for CONNECTION`). The session dials
  the binding, never the request: only how the SSH host is reached (identity
  file, SSH client) comes from the request. Only engines with servers can
  be bound.
- The policy is in the vault, not in configuration, so a program that can
  edit a config file cannot approve itself. Its zero value asks every time
  (`PolicyAsk`); `PolicyOnce` remembers a yes until the agent is locked;
  `PolicyAllow` never asks. `Decide` is pure, and a policy it does not know
  asks.
- The vault's format is 2. A format 1 file is refused, not upgraded. The
  cost its header names is bounded on parse. Passwords go in and come out of
  `secret` as copies, and `Vault.Close` overwrites the key and passwords.
- The agent starts locked. Its socket is made with `broker.Listen`, so it is
  the user's alone, and a caller the system says is another user is
  refused. The protocol is HTTP with JSON lines, each with a `type`
  (`agent/wire.go`). A session lasts while the response to
  `POST /v1/session` stays open, and ends when the caller closes it, the
  agent is locked or it stops. Locking closes every connection through
  every session.
- A request waits up to `Options.Wait`, by the agent's clock, to be unlocked
  and answered; no answer is a no. The caller is told each wait
  (`State`).
- The question a person is asked is the agent's own: the entry, the bound
  address and SSH host, the database, the caller as the system reports it
  (`PeerCaller`: SO_PEERCRED on Linux, LOCAL_PEERPID on macOS, then its
  command line and its parent's), and the purpose shown as the caller's own
  words. What the caller says is made one printable line first. One
  question is asked at a time.
- The audit log (`Options.Logger`) has every request, its outcome, failed
  logins and ended sessions, and never a password.
- The keyring reads the vault again when its file changed, with the key it
  holds. A vault under another passphrase, or no vault, locks it; one that
  cannot be read yet (half written) leaves it as it was.
- `login` proves the password and never sends it: PostgreSQL SCRAM (or a
  server that asks for nothing), MariaDB `mysql_native_password` and
  `ed25519`. A server that asks for it in the clear is refused. A
  PostgreSQL client may name only the session's database (a server session
  is the `postgres` database); MariaDB's login is forced to the session's
  database, and a later `USE` is the server's grants' business. Cancel
  requests are passed on.
- A session's socket offers no TLS: MariaDB's tools need `--skip-ssl`, the
  drivers no TLS, any user and no password. To the server the proxy speaks
  TLS whenever it offers it, unverified (`serverTLS`), and in the clear
  when it does not: PostgreSQL asks first and dials again on a no, as
  libpq's `sslmode=prefer`; MariaDB sends its SSLRequest when the greeting
  offers TLS, so its login goes one sequence number on.
  A caller of the library may set `Server.TLS`, which is then required
  and verified as it says, with nothing in the clear (`ErrNoTLS`), or
  `Server.Plain`; siphon itself sets neither. Nor does it set
  `Server.Compress`, which asks a MariaDB server for the protocol's zlib:
  `compressed` (`login/compress.go`) packs and unpacks on the server's side
  only, and numbers the server's packets again for the client.
- The PostgreSQL login takes nothing from the agent's environment or the
  user's files: `pgConnString` names every key a `PG*` variable could set,
  and `pgServerConfig` sets every field again. A `PGSERVICE` that names no
  service is the one thing that still fails it.
- The PostgreSQL login calls `SyncConn` before `Hijack`: pgconn starts a
  background read when a write is slow, and a conn taken over with that
  read still pending loses the server's next reply to it.
- `secret.Entry` leaves its password out of JSON; only the vault's own
  stored form writes it.
- Session sockets are in a new 0700 directory under `/tmp`, made with the
  `os` package, and the server is dialed with `net`; `PeerCaller` reads
  `/proc` directly on Linux. These are exceptions to the runtime rule, like
  the socket directories of SSH and tools.
- The agent does not call `broker.Harden`; the process that runs it does,
  before it is unlocked.

## Operations

`ops` is what the command line and the MCP server call; neither decides
anything an operation decides. Things to keep true:

- A request type is the one definition of what an operation takes. Its
  `json` key names it everywhere: the flag (`_` as `-`, unless a `flag`
  tag names another; `flag:"-"` is an argument; `flag:",array"` does not
  split on commas), the MCP tool's input, and, for a transfer, the profile
  key (`yaml`, `-` when a profile may not set it). The `jsonschema` tag is
  its one description: flag help, tool schema, config schema. The zero
  value of every field is the default.
- A transfer profile is decoded into a `TransferRequest` and overlays only
  what the caller did not give (`Given`, the keys the caller set, or else
  the fields that are not zero).
- Each call reads the configuration again (under `Ops.mu`) and makes its
  own client and connectors, so a `password_command` runs once per call.
  A target's port is filled from the engine's `Caps.DefaultPort` right
  after it is resolved.
- The write policy is the invocation's: without `AllowWrites` a query is
  read-only and a transfer or restore must be a dry run
  (`ErrWritesNotAllowed`). A backup only makes a new directory and is
  always allowed. The command line allows writes.
- A transfer into a database backs up first what it would lose, into
  `recovery-<backup name>` in the backup directory, unless `no_backup`,
  rows are only appended, or the destination is a file. Backups are named
  `<connection>-<database>-<date>-<time>` unless `backup_name_format` says
  otherwise, by the runtime's clock; a name taken gets `-2`, `-3`.
- A target whose password is a vault `secret` is reached through the
  agent: `agentConnector` asks for a session (`Sessions`), dials its
  socket, and logs in as nobody (`Preauthenticated`). The password never
  passes through ops. Every other target goes through `connect.Direct`.
  The purpose the agent shows is the invocation's command line and `Via`.
- Passphrases and passwords are read only through `Invocation.AskSecret`;
  without one the call is refused (`ErrNoTerminal`). The vault is
  `SIPHON_VAULT` or `vault` in the data directory, the agent's socket
  `SIPHON_AGENT_SOCK` or `agent/agent.sock` in the state directory.
- Every error a call returns is an `*ops.Error` with a stable `Code`
  (`CodeOf`); agent errors are `agent-<code>`. `NewEnvelope` is the JSON
  of a result: `{"siphon": 1, "op", "ok", "result", "error"}`.
- `ops.Engines()` is mariadb, postgres and sqlite; an engine is added
  there when it is merged.

## The MCP server

`siphon mcp [--allow-writes]` serves `mcp.NewServer` on standard input and
output. Things to keep true about `mcp/`:

- A tool decides nothing an operation decides: it calls one method of
  `ops.Ops`. Its input is the ops request (the query tool's,
  `QueryInput`, embeds it), its schema derived from the type with the
  `jsonschema` tags as descriptions, less the keys the tool excludes
  (`tool.excluded`, each with why). The schema allows no other key, so an
  excluded one is refused before the tool runs.
  `TestTools_EveryRequestFieldIsReachableOrExcluded` fails when a request
  gains a field its tool neither takes nor excludes.
- Its output is the ops result as structured content (and the same JSON as
  text), against an output schema from the result's type (`typeSchemas`:
  an `ops.Duration` is a string). A call that fails returns `isError` and
  ops' envelope (`ops.NewEnvelope`: the error's code, and whatever the
  operation returned before it failed) as text only: it does not match the
  output schema, which a client may check failed calls against.
- A transfer's `Given` is the keys the call sent, so a profile fills in
  only what the call left out, and a call can give `false` or `0` over a
  profile's setting, as a flag can on the command line.
- Endpoints are connection names only (`Invocation.NamesOnly`): no URL, and
  no tool takes `ssh`, `password_env`, `from_ssh`, `to_ssh`,
  `from_password_env` or `to_password_env`. The connections tool shows name,
  engine, database and readonly, never host, user, SSH host or where a
  password comes from; `conn_test` drops `via`.
- The write policy is ops' (`Invocation.AllowWrites` from `--allow-writes`):
  without it a query is read-only and a transfer or restore must be a dry
  run. With it, a query is still read-only unless the call sets `write`
  (`read_only` is not an input); `write` without `--allow-writes` is
  `writes-not-allowed`. `backup_create` is always allowed. A query returns
  at most `DefaultMaxRows` (200) rows unless `max_rows` says otherwise;
  there `max_rows` 0 is the default, not every row, and the query tool's
  schema says so in place of ops' description.
- Each call reads the configuration again (ops does) and is its own
  invocation: no terminal (`AskSecret` nil, not `Interactive`), the command
  line the agent shows is `siphon mcp TOOL {arguments}`, and `Via` names
  the client as it introduced itself.
- A call that sends a progress token is sent its steps (ops events) and its
  waits for the agent as progress notifications. Progress is the plan's
  finished steps against its total and rises with every notification,
  never reaching the next whole step before it finishes.
- `Serve` writes only protocol messages to its writer: nothing else may
  print to standard output while `siphon mcp` runs.

## The command line

Things to keep true about `cli/`:

- It imports `ops`, `mcp` (for `siphon mcp` only), and below them only
  `engine`'s types where a result carries them. A command binds its flags with `bindRequest`, calls one
  method of `Ops` with `App.invocation`, and renders with `finish`.
- Results go to standard output; progress, waits, notices and errors to
  standard error. `--json` prints the envelope, the error included; the
  steps and waits are still shown on standard error, as plain lines (no
  live line), as anywhere but a terminal.
- A run that fails (an error, or a step that failed) prints no line that
  says it was done: `finish` passes the error to the text, and only the
  steps before it and the error are shown.
- A secret is read only from a terminal (`Console.AskSecret`, both ends a
  terminal, without echo), never from arguments, the environment or a
  pipe. Tests give `WithSecretReader`.
- `agent run` hardens the process (`broker.Harden`) before it serves, and
  asks a dialog and, when it has one, its terminal. `agent start` runs
  `agent run --log` detached and waits for its socket.

## Commands

```sh
mise run check             # verify, and outdated
mise run verify            # build, lint (go vet + golangci-lint), unit tests with the race detector
mise run outdated          # what has a newer release
mise run test              # unit tests, with the race detector
go test ./internal/conformance/ -run TestConformance_FakeServer -v  # shared cases, fake engine
go test ./ -run 'TestBackup|TestRestore' -v  # backups on the fake engine
go test ./cli/ -run TestRun_Version -v   # one test
go test ./ops/ ./cli/ -race      # operations and commands, on the fake engine
go test ./mcp/ -race             # the MCP server, on the fake engine
stack/stack.sh run go test -race -tags integration -count=1 ./mcp/...  # the MCP server on the stack
go generate ./internal/configschema  # write schemas/siphon-config.json again
stack/stack.sh run go test -race -tags integration -count=1 ./ops/... ./cli/...  # both on the stack
stack/stack.sh run go test -race -tags integration -count=1 ./engine/mariadb/...  # MariaDB on the stack
mise run stack             # build and start the development stack
mise run doctor            # the container engine, and the tools in the image
mise run seed              # load the base dataset into the sources and the SQLite file
mise run seed:vault        # the stack's passwords into its vault (passphrase siphon)
mise run fixture:<name>    # objects, large, edge, app: more data in the sources
mise run test:integration  # integration tests, in the tools container
mise run siphon -- conn test src   # siphon in the tools container
mise run shell             # a shell there, siphon built and completing
stack/stack.sh run go test -race -tags integration -count=1 -v ./stack/...  # end to end, and the stack's own configuration
stack/stack.sh run CMD...  # one command there
stack/stack.sh run go test -race -tags integration -count=1 ./engine/postgres/...  # PostgreSQL on the stack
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
  `siphon-remote` (`/state/ssh`), the SQLite file (`/state/sqlite/shop.db`),
  backups (`/state/backups`), the vault and the agent's socket.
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
  (`compose exec`), and the SQLite file's through `sqlite3` in the tools
  container. `stack/load NAME` loads `fixtures/<engine>/NAME.sql` into
  `shop` on the sources (`maria-src`, `remote-maria`, `pg-src`,
  `remote-pg`) and into `/state/sqlite/shop.db`; a fixture that is a
  database of its own (`app`) goes into a database of its name, made again
  on the sources and made empty on `maria-dst`. Never into a destination's
  `shop` or a test's database.
- `.siphon/config.yaml` names services (`maria-src:3306`), which resolve
  only on the stack's network, and paths in `/state`. The sources'
  connections are `readonly`: the integration tests read their `shop`. The
  `*-vault` connections name a `secret`; every other one keeps the stack's
  throwaway password in the file.
- The tools container sets `SIPHON_VAULT` (`/state/vault`) and
  `SIPHON_AGENT_SOCK` (`/state/agent/agent.sock`), so siphon run there uses
  the stack's vault and agent; tests set both to directories of their own.
  The socket is on the volume, so an agent run in one tools container
  serves another (each `mise run shell` is a container of its own).
- `stack/seedvault` keeps each password with `ops.SecretSet`, so an entry
  is bound exactly as `siphon secret set NAME --for CONNECTION` binds it,
  under the passphrase `siphon`: the sources' entries `allow`, the
  destinations' `ask`. It writes only a vault inside `SIPHON_STACK_STATE`
  and refuses any other, keeps a vault the passphrase opens (and its other
  entries), and replaces one it does not open. It is the stack's tool,
  never a way into the `siphon` binary.

## Testing

- `sandbox.NewSandbox(t, nil)` from cli-toolkit gives a jailed temp directory
  and a test runtime. Use `sb.Runtime()`.
- Assertions use `github.com/stretchr/testify/require`.
- A command is tested through `cli.Run`, with standard output and standard
  error apart (`run` in `cli/cli_test.go`).
- Tests that need the stack carry `//go:build integration` and run in the
  tools container, after `mise run stack` and `mise run seed`. They make
  databases and users of their own, named after the test, and only read the
  seeded `shop`.
- Configuration is tested on files in the sandbox (`newService` and
  `writeTier` in `config/service_test.go`); `Resolver` on a `Config` built
  in the test, with its own `Getenv`.
- Both SSH carriers are tested without the stack against `internal/sshtest`
  (`transport/*_test.go`); the program carrier's tests run the installed
  ssh program and are skipped where there is none. Socket directories go in
  a short root made for the test, which is checked to be empty after
  `Close`. Half-close is checked on both carriers, through `Dial` and a tool
  socket (`requireHalfClose`: write, `CloseWrite`, then read the answer).
- `transport/transport_integration_test.go` takes both carriers through the
  stack's `remote` (its ssh config in `$SIPHON_STACK_STATE/ssh/config`, host
  `siphon-remote`) to MariaDB and PostgreSQL, with the real client tools on
  a tool socket, and checks refusals, an unknown host key, ssh-agent logins,
  and that no directory or ssh program is left behind (child processes of
  the test only). `stack/stack.sh run go test -race -tags integration -count=1 ./transport/...`
- The agent is tested on a socket of its own under `/tmp` with the sandbox's
  runtime and test clock (`agent/harness_test.go`): waits run out by
  `Advance`, and approvals come from an approver written in the test. No
  test shows a dialog or reads a terminal, and none approves for a running
  agent. A fake `Hopper` stands in for SSH.
- `login/stack_integration_test.go` runs each handshake against the stack's
  sources and destinations, with users of its own (`login_*`) where it
  needs them; `agent/stack_integration_test.go` serves sessions to every
  server, the ones behind `remote` through a test hopper on
  `golang.org/x/crypto/ssh`, and checks that no client's arguments or
  environment hold a password:
  `stack/stack.sh run go test -race -tags integration -count=1 ./login/... ./agent/...`.
- `engine/sqlite` is unit tested on files in `t.TempDir()` through the
  driver (in the process, no client tool), and its plans by their commands.
  `engine/sqlite/sqlite_integration_test.go` runs `internal/conformance` and
  the engine's own cases (views and triggers, awkward data, the known
  losses, AUTOINCREMENT, 300,000 rows, a `~/.sqliterc` that is ignored) on
  files of the test's own, seeded from `fixtures/sqlite/` with the shell:
  `stack/stack.sh run go test -race -tags integration -count=1 ./engine/sqlite/...`.
  The `.sqliterc` case writes the container's own home, so it runs only
  where `SIPHON_STACK_STATE` is set and never in parallel.
- A package whose tests run the fake engine's tools has a `TestMain` that
  calls `fakeengine.RunToolIfAsked()` first, and passes
  `fakeengine.LookPath` as the client's `LookPath`. The tools' environment
  sets `GORACE=atexit_sleep_ms=0`, or every race-built tool would wait a
  second as it exits.
- A behaviour every engine shares is a case in `internal/conformance/`, not
  a test of one engine. `Run` takes a `Harness` (a client, the engine, and
  targets that are seeded, empty and missing), so it is tied to no engine.
  The harness names a test's databases after it and its package (`Name`:
  the packages' tests run at once, and ops and mcp have tests of the same
  name on the same servers), keeping a hash of a long name, so cases whose
  names differ only in the middle do not share one; a case that needs a
  second seeded or empty database makes it in a subtest (`step`). Backups go in the test's `t.TempDir()`. The
  backup cases: a round trip, some tables and a partial backup, a snapshot
  restored whole, a tampered backup refused before connecting, a database
  that is not empty refused, a missing database made, and a transfer's
  recovery backup.
- `engine/mariadb`'s planner is tested on the commands it produces, with
  `Facts` given directly (`plan_test.go`). Its integration tests make
  databases of their own on `maria-src` and `maria-dst`, named after the
  test (`conformance.Name`), as root, grant them to `siphon`, who moves
  them, and drop them and the grant at the end (`server.database`,
  `server.grant` in `harness_integration_test.go`). Fixtures go in through
  the `mariadb` client, then `ANALYZE TABLE`, so row estimates decide
  chunking as they would. The shared cases get the shop alone; the objects
  fixture's trigger would fire in their rows-only cases. Beside them:
  objects, awkward data and a split table in parallel, a snapshot, a
  snapshot of some triggers, a file in load order, views apart from
  routines, rows only, `KeepDefiner` (as root), facts, read-only queries, created databases, the `app` fixture's
  definitions compared, both SSH carriers through `remote`, and sessions
  served by `login` as the agent serves them.
- Backups are tested on the fake engine (`backup_test.go`); what a restore
  keeps of a manifest written by hand (`restore_units_test.go`), and the
  format on its own in the sandbox (`archive/archive_test.go`).
- `engine/postgres` plans are tested on the calls they produce
  (`plan_test.go`) and its rewrites on text (`dump_test.go`), with no
  database. On the stack, each test makes databases of its own on pg-src
  and pg-dst (`newDatabase`, loading `fixtures/postgresql/` and running
  `ANALYZE`) and drops them; the conformance cases run from pg-src to
  pg-dst, and its own tests cover the inventory, queries, `NOT VALID`
  keys, a drop that dependents refuse, a `Where` that tries to write the
  source, `only routines`, a dump file psql
  loads, both SSH carriers to remote-pg (a database made there, the
  `large` table in chunks), and agent sessions stood in for by
  `login.Serve`.
- Tests that pipe programs use `/bin/sh` and are built only off windows
  (`//go:build !windows`).
- `ops` is tested on the fake engine, which passes for MariaDB and SQLite
  (`as` in `ops/harness_test.go`: config reads only the engines siphon
  has), through a configuration written in the sandbox. Waits and sessions
  are tested with a `Sessions` of the test's own that passes connections
  on to a fake server that asks for no password; a real agent runs on a
  socket under `/tmp` with an approver written in the test. Its stack
  tests (`ops_integration_test.go`) read `shop` on maria-src and pg-src
  through readonly connections and write only databases of their own on
  maria-dst and pg-dst.
- `mcp` is tested through the SDK's in-memory transport and a client of
  the test's own (`harness_test.go`: `call`, `ok`, `fails`, `refused`), on
  ops over the fake engine with a configuration in the sandbox; agent
  sessions and their waits with a `sessions` of the test's own. The tool
  table, the schemas and progress are tested inside the package
  (`tools_internal_test.go`). `cli/cmd_mcp_test.go` runs `siphon mcp` on
  pipes. On the stack (`mcp_integration_test.go`) each tool is compared
  with its operation called directly, for MariaDB, PostgreSQL and through
  `remote`, and transfers, backups and restores write only databases of
  the test's own on maria-dst and pg-dst.
- `cli` is tested through `cli.Run` with `fakeOps` (`cli/harness_test.go`),
  secrets from `WithSecretReader`, editors from `WithEditor`, approvals
  from `WithApprover`. `agent run` runs in a sandbox of its own and is
  worked from another. A test approves only for the agent it started.
  Failed runs are tested with `noTools` (a `LookPath` that finds nothing)
  and a cancelled context (`runContext`).
- `stack/seedvault/main_test.go` seeds a vault in a sandbox from the
  repository's own `.siphon/config.yaml` and checks every binding, policy,
  and that no other vault is written. On the stack
  (`seedvault_integration_test.go`) every connection of that file answers,
  and an agent on a vault the seed filled, in a directory of the test's
  own, logs in to every `*-vault` connection, asking only about the
  destinations.
- `stack/e2e/e2e_integration_test.go` (`TestEndToEnd`) is siphon as a
  person uses it: users of the test's own (`t_e2e_siphon`; on `maria-dst`
  with ed25519, on `pg-src` a member of `pg_read_all_data`, so nothing is
  granted inside `shop`, whose dumps other tests compare) with a password
  made up for the run, kept with `secret set
  --for` through `cli.Run` and a terminal of the test's own, `agent run`
  with an approver written in the test, then for MariaDB and PostgreSQL
  conn test, inspect, sql, a transfer, a backup, verify and a restore, all
  through the agent, a refused approval (`agent-refused`, nothing done) and
  a locked agent (`agent-timeout`). While they run it reads every process's
  `/proc/PID/cmdline` and `environ` and every file under `/tmp` (but go's
  own `go-build*`), and fails if the password is in any, in anything siphon
  printed or in the agent's log, or if no client tool was seen running.
  `TestWatcherFindsALeak` proves the watcher finds a planted one. Its
  runtimes use the machine's clock (`clock.OsClock`): a test runtime's
  clock stands still, and the agent's waits would never run out.
