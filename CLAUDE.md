# CLAUDE.md

Guidance for working in this repository.

## State of the project

siphon moves databases around: transfer between databases, and backup and
restore, for MariaDB, PostgreSQL and SQLite. It is being rebuilt on the
`next` branch, and **nothing is written yet**. This file describes only what
exists in the tree. Update it when code lands, never ahead of it.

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
  tools are installed or run on the development machine. Everything that
  talks to a database runs in a container.
- **Dependencies stay current.** Add new ones at their latest release.
- Conventional commits (`feat:`, `fix:`, `refactor:`), subjects of at most 72
  characters.
