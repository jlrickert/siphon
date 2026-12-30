# siphon

Transfer databases, and back them up and restore them. MariaDB, PostgreSQL and
SQLite.

siphon is a Go library, with the `siphon` binary as a thin caller of it.
Nothing here is stable yet, so there is no user documentation.

## Development

Requirements: [mise](https://mise.jdx.dev) and Docker or Podman. Nothing else
is installed on the host: no database, and no database client tools.

```sh
mise install              # Go, golangci-lint, goreleaser
mise run verify           # build, lint, unit tests
mise run check            # verify, and nothing behind its latest release

mise run stack            # build and start the example databases
mise run doctor           # the container engine, and the tools in the image
mise run seed             # the base "shop" dataset into every source
mise run fixture -- large # more data: objects, large, edge or app
mise run test:integration # integration tests, in the tools container
mise run siphon -- version # siphon in the tools container
mise run shell            # a shell there: siphon on the PATH, with completions
mise run stack:down       # stop, keep data
mise run stack:reset      # remove data, keys and backups
```

The stack is described in [stack/README.md](stack/README.md).

## License

Apache-2.0. See [LICENSE](LICENSE).
