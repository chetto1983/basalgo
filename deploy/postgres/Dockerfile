# Postgres with WAL-G, which sends every change to object storage. WAL-G publishes no image, and
# its module path lacks the major version, so the commit of v3.0.10 is named instead of the tag.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
RUN CGO_ENABLED=0 GOBIN=/out go install -trimpath -ldflags="-s -w" \
    github.com/wal-g/wal-g/main/pg@c4f30d45e0ff829df1ca68033992e48c16051fcc

FROM postgres:19.0-alpine@sha256:6b82e2d3451fb17269ec8993e3aaad8e02f8d729c8c207a0a3cb83a3e938b6b8
COPY --from=build /out/pg /usr/local/bin/wal-g
COPY restore.sh /usr/local/bin/restore
