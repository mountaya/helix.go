# REVIEW.md

What a failure looks like in helix.go. A reviewer, an agent's or a person's, reads it before a
diff. Style is not a finding here: `mise run lint` owns it, and the house conventions are in
`.agents/skills/google-go-style/`.

## What breaks a consumer

- **A public change with no release note.** Exported names, signatures, defaults and behaviour
  are a contract with every consumer: a status code that changes (a `404` that becomes a `405`),
  an option that now bounds something it did not, a default that moves. Each is described in the
  release notes by what it does for any consumer.
- **A module that only builds in the workspace.** Every integration builds on its own, with
  `GOWORK=off`: its `go.sum` complete, its local `replace` to the root kept. A change to the
  root's exported API reaches every integration that uses it, and each one's tests run.
- **A bound that does not bound.** A timeout, a budget or a deadline is followed to every call
  made under it. A layer that runs outside it (a middleware ahead of a handler under
  `rest.WithoutTimeout`), a driver that retries until its context ends, or a goroutine started on
  `context.Background()` holds a caller past it. A test pins that the call ends within the bound.
- **A goroutine with no owner.** Every goroutine an integration starts ends when the call that
  started it returns or when the Service stops, and `Stop` ends within its budget, an open stream
  included.
- **An answer a dependency decides alone.** The router and the drivers have behaviour of their
  own on paths helix.go does not see: a panic turned into an empty `200`, a `405` answered `404`
  for some route shapes, a read retried without end. A change near routing, recovery, error
  mapping or a driver's options has a test through the public surface (`Handler()`, the
  integration's methods), not only through helix.go's own functions.

## What leaks

- **A consumer in the library.** Documentation, examples, test fixtures and comments name no
  consumer, its domain, its data or its repositories. A change made for one consumer is
  described by what it does for any.
- **A secret or a user's data in telemetry.** A route's parameters, a key's name or a query's
  values reach a span only behind the option that records them (`RecordRouteParams`,
  `RecordKeys`, `WithRedactedPath`).

## What drifts

- **The godoc, the README and the example apart.** An option, a default or a behaviour is
  described in its godoc, in its integration's `README.md` and in the example that shows it, and
  the three change together.
- **A version written twice.** Every tool version is in `mise.toml`, which CI installs from.
