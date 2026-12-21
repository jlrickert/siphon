# Where the development stack's client-side work runs: integration tests and
# siphon itself against the stack. It carries Go and every engine's client
# tools, so none of them is needed on the host.
#
# The clients come from each project's own package repository, at the release
# the stack's source databases run: a dump tool older than its server is the
# one combination the tools do not promise to handle.
FROM golang:1.27.5-trixie
ARG MARIADB_VERSION=13.1
ARG POSTGRES_VERSION=19
RUN install -d /etc/apt/keyrings \
 && curl -fsSL https://mariadb.org/mariadb_release_signing_key.pgp -o /etc/apt/keyrings/mariadb.pgp \
 && curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc -o /etc/apt/keyrings/postgresql.asc \
 && echo "deb [signed-by=/etc/apt/keyrings/mariadb.pgp] https://mirror.mariadb.org/repo/${MARIADB_VERSION}/debian trixie main" \
      > /etc/apt/sources.list.d/mariadb.list \
 && echo "deb [signed-by=/etc/apt/keyrings/postgresql.asc] https://apt.postgresql.org/pub/repos/apt trixie-pgdg main" \
      > /etc/apt/sources.list.d/postgresql.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      mariadb-client "postgresql-client-${POSTGRES_VERSION}" sqlite3 openssh-client bash-completion vim \
 && rm -rf /var/lib/apt/lists/*
# The repository is mounted from the host and owned by another user.
ENV GOFLAGS=-buildvcs=false
WORKDIR /src
