## What and why

<!-- What this changes, and the problem it solves. Link the issue: "Fixes #123". -->

## Checks

- [ ] The title is a Conventional Commit (`fix: ...`, `feat: ...`, `feat!: ...` for a breaking change).
- [ ] Tests cover the change.
- [ ] `pnpm check` passes (`go vet`, `go test -race`, the release kit's tests and Prettier).
- [ ] Any change to the install layout, the status files, the feed format, the CLI's verbs, exit codes or config fields
      is called out above, and stays compatible with devices already in the field.
