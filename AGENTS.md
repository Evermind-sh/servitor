# servitor

<!-- evermind-home:start -->

## Evermind home repo

This repo is public. If you work on Evermind and can open its private home repo
(`~/WebstormProjects/evermind-home`), read that repo's `AGENTS.md` before starting. If you can't, skip
this section: everything needed to work here is in this file and `CONTRIBUTING.md`.

_Generated from Evermind's home repo; edits to this block are overwritten._

<!-- evermind-home:end -->

## This repo

`servitor`, a signed, atomic update pipeline for Unix devices, written in Go: the `engine`, `report` and `trustlist`
packages, the `device-update` CLI for products not written in Go, and a host release kit (`releasekit/`, Python, shell
and a Cloudflare Worker). [README.md](README.md) documents the packages, the feed format and the on-device layout. It is
open source and not published to a package registry: Go modules resolve from its `vX.Y.Z` tags.

Don't commit time-tracking or session records here, and name no product that uses it: examples use generic names
(`/opt/app`, `updates.example.com`).

- **The install layout and the status files are a contract** with boot stubs and menus on shipped devices (README,
  "Install layout under the root"). Add fields; never rename or remove them.
- **Changes are breaking for someone.** Products pin a tag and the SHA-256 of the binary they ship, or a `go.sum`
  checksum. Keep the CLI's verbs, exit codes and config fields compatible, and call out any change to them in the pull
  request.
- **Checks:** `pnpm check` runs everything CI runs: `go vet`, `go test -race`, the release kit's Python and Node tests,
  and Prettier. Run it before pushing. The Nx targets are in `project.json`.
- **CI is Nx Cloud CI** (`.nx/pipelines/ci.yaml`). Don't add GitHub Actions workflows.
- **Releases:** `./release.sh vX.Y.Z [--publish]` builds reproducible binaries into `dist/` (ignored by Git); publishing
  needs a clean tree at a pushed tag. Keep the toolchain line in `go.mod` pinned so every machine builds the same bytes.
- **Never commit signing keys, DSNs or tokens.** Only public keys and trust lists belong in the repo; tests use made-up
  values.
- Keep the supply-chain settings in `pnpm-workspace.yaml`. If an install trips one, ask before adding an exception.
- Markdown files are named in SCREAMING_SNAKE_CASE (`CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`), wherever they live.
- Pull request titles are Conventional Commits (`fix: ...`, `feat: ...`).
