# Contributing

Thanks for helping. This guide covers setting up the repo and making a change.

## Before you start

- For a bug, [open an issue](https://github.com/Evermind-sh/servitor/issues/new/choose) with the smallest config,
  feed and commands that show it, what servitor printed and what you expected.
- For a new feature, or a change to the feed format, the install layout, the CLI or the Go API, open an issue first so
  the approach can be agreed on before you write code. Devices in the field depend on all of these.
- Small fixes (typos, a missing test case) can go straight to a pull request.

## Set up

You need:

- macOS or Linux.
- [Go](https://go.dev/dl/) 1.24 or newer. The `toolchain` line in `go.mod` names the exact compiler releases are built
  with; with `GOTOOLCHAIN=auto` (Go's default) Go fetches it for you.
- Python 3.11 or newer with [cryptography](https://pypi.org/project/cryptography/), for the release kit's tests.
- Node.js 24 (`.node-version` names it) and pnpm, for the check tools and the Worker's tests. `corepack enable`
  installs the pnpm version `package.json` names.

```sh
git clone https://github.com/Evermind-sh/servitor.git
cd servitor
pnpm install
```

`pnpm install` will not install a version published less than a day ago or one published with weaker trust than
earlier versions, and no dependency may run install scripts (`pnpm-workspace.yaml`). If an install fails on one of
those checks, say so in your pull request rather than turning the check off.

## Layout

```
update.go            the v0.1 primitives (Lock, Signer, Digest, Activate)
engine/              the update pipeline: feed, download, verify, unpack, install, trial, rollback, prune
report/              crash, error and telemetry reports as a queue of Sentry envelopes
trustlist/           the trust-list key format
cmd/device-update/   the CLI for products not written in Go
releasekit/          host tools for staging, publishing and serving releases (Python, shell, a Cloudflare Worker)
tests/               the release kit's tests
release.sh           builds the release binaries into dist/
```

## Commands

| Command                            | What it does                                                  |
| ---------------------------------- | ------------------------------------------------------------- |
| `pnpm check`                       | Everything CI runs                                            |
| `pnpm nx vet servitor`             | `go vet ./...`                                                |
| `pnpm nx test servitor`            | `go test -race ./...`                                         |
| `pnpm nx test-releasekit servitor` | The release kit's Python tests                                |
| `pnpm nx test-worker servitor`     | The release kit's Worker tests                                |
| `./release.sh`                     | Builds the binaries and `releasekit.tar.gz` into `dist/`      |
| `pnpm format`                      | Formats the Markdown, YAML, JSON and JavaScript with Prettier |

Go code is formatted with `gofmt`.

## House rules

- **The on-device files are a contract.** The install layout, `status.json` and the other files under the root are
  read by boot stubs and menus on devices already shipped. Add fields; never rename or remove them.
- **Fail safe.** A failed or interrupted update must leave the device on a release that works. Test the failure paths,
  not just the happy one.
- **No new dependencies** in the Go module without discussing it first. Devices run servitor with nothing else
  installed.
- **Comments say why.** Explain the reason, the constraint or the surprise, not what the next line does.
- **The README is part of the change.** Update it when a field, a verb, an exit code, a file or a limit changes.
- **No secrets.** Tests use made-up keys, DSNs and hosts (`updates.example.com`).

## Pull requests

- Keep each pull request to one change, with tests.
- Run `pnpm check` before pushing.
- Title the pull request and write commit messages as [Conventional Commits](https://www.conventionalcommits.org):
  `fix: ...`, `feat: ...`, `docs: ...`, `chore: ...`, with a `!` after the type (`feat!: ...`) for a breaking change.

## Code of conduct

Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).
