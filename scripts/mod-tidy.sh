#!/usr/bin/env bash

set -euo pipefail

# Tidies every module standalone: go.work regenerated, the workspace's build list synced into each
# member's go.mod, then `go mod tidy` in the root and in each integration ecosystem.json lists, with
# the workspace off, so each go.sum is complete for the standalone builds CI runs. `mise run init`
# runs it.

export GOPRIVATE="github.com/mountaya/*"

# The tools come from mise.toml, at the versions CI runs.
for tool in go jq; do
  command -v "$tool" >/dev/null 2>&1 || { echo "$tool not found: run \`mise install\` (https://mise.jdx.dev), then \`mise run init\`" 1>&2; exit 1; }
done

# go.work is gitignored, so it does not exist on a fresh clone. Create it before
# `go work use`, which is fatal without it.
[ -f go.work ] || go work init

go work use -r ./

rm -rf go.sum go.work.sum

# Align the workspace build list before tidying. `go work sync` writes resolved
# versions back into each member's go.mod, so it has to run first: doing it last
# can bump a requirement after go.sum was written, leaving the module unbuildable
# on its own.
go work sync

# Every `go mod tidy` below runs with GOWORK=off on purpose. In workspace mode the
# resolved hashes land in go.work.sum, which is gitignored, so the module's own
# go.sum comes out incomplete and standalone builds (what CI does, since go.work
# is absent on a fresh clone) fail on a missing go.sum entry.
GOWORK=off go mod tidy

integrations=$( cat ./ecosystem.json | jq -r '.integrations[] | .id' | cat )
for mod in $integrations; do
  cd ./integration/$mod

  rm -rf go.sum
  GOWORK=off go mod tidy

  cd ../../
done
