<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="brand/logo-dark.svg">
    <img alt="servitor" src="brand/logo-light.svg" width="320">
  </picture>
</p>

# servitor

A signed, atomic update pipeline for Unix devices: a Raspberry Pi, a handheld, a kiosk, any Linux or macOS box that
installs releases from a feed and must never be left half-updated. It downloads, verifies Ed25519 signatures, installs
each release in its own folder, switches with one atomic link, boots new releases on trial and rolls back the ones that
fail.

A product uses it one of three ways:

- **Go products** import the engine.
- **Other products** ship the `device-update` binary and a JSON config.
- **Legacy adapters** call the v0.1 primitives.

Products need no runtime dependencies. Building from source needs Go 1.24 or newer. Releases are built with the toolchain pinned in `go.mod`.

servitor is not published to a package registry. Go products import it by its module path, which resolves from this
repo's `vX.Y.Z` tags:

```sh
go get github.com/Evermind-sh/servitor@latest
```

Other products build `device-update` from a tag (`./release.sh vX.Y.Z` writes the binaries to `dist/`), or take the
binaries attached to a GitHub release, and pin their SHA-256 (see [Releasing and pinning](#releasing-and-pinning)).

## Packages

| Package             | What it holds                                                                                                                                                                                                                                                                                                                                                                                                   |
| ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `updater` (root)    | The v0.1 primitives: `Lock`, `Signer`, `Digest` and `Activate` with `Hooks`. Unchanged and still supported.                                                                                                                                                                                                                                                                                                     |
| `engine`            | The whole pipeline. It reads the feed, downloads (resuming on a dropped link and stopping a stalled one), checks the SHA-256 and the Ed25519 manifest signature, and unpacks a zip or `.tar.gz` with path, link and size limits. Then it checks the tree signature and `VERSION`, installs into `v<version>/`, moves `current` and handles the trial, rejected releases, pruning, the status file and the lock. |
| `report`            | Crash, error and telemetry reports: errors, notes, panics, app exits, a transaction per command with a span per update phase, and log lines, queued on the device as Sentry envelopes and sent from the queue. See [Reports](#reports).                                                                                                                                                                         |
| `trustlist`         | The key format shared by devices and release tools: base64 or hex raw Ed25519 keys, one per line. It also accepts PEM `PUBLIC KEY` blocks, the format `openssl pkey -pubout` writes.                                                                                                                                                                                                                            |
| `cmd/device-update` | The CLI: a config-file pipeline, the release tools and the v0.1 primitives.                                                                                                                                                                                                                                                                                                                                     |

### Install layout under the root

```
current -> v<version>    v<version>/VERSION ...    staging/
updates/status.json  lock  request  trial  trial-boots  rejected  download-<id>.*
```

These files are a contract with boot stubs and menus. Fields may be added, but never renamed.

## Feed format

Every answer is wrapped as `{"ok": true, "data": Feed}` or `{"ok": false, "code": ..., "error": ...}`.

```json
{
  "product": "table",
  "platform": "pi5",
  "channel": "stable",
  "current": "",
  "latest": "1.2.0",
  "steps": [
    {
      "id": "1.2.0-full",
      "version": "1.2.0",
      "kind": "full",
      "fromVersion": null,
      "sizeBytes": 123,
      "sha256": "<hex>",
      "download": "1.2.0-full.tar.gz",
      "manifest": "{\"version\":\"1.2.0\",\"sha256\":\"<hex>\",\"signature\":\"<base64>\"}"
    }
  ]
}
```

**Signatures.** `signature` is Ed25519 over the hex `sha256` string. An archive may also carry `SHA256SUMS` and `SHA256SUMS.sig`. When it does, the whole tree must verify, and patches require it. The archive must contain `VERSION` at its root.

**Downloads.** `download` is either an absolute URL or a plain file name resolved under `<base>/v1/`. Downloads resume with HTTP `Range`.

**Versions.** Versions follow `MAJOR.MINOR.PATCH[-pre]` with no leading zeros. A feed can never take a device backwards.

The feed is fetched in one of two ways:

- **Query (backend):** `GET <base>/v1/updates?platform=&version=&channel=&patches=1` (and `&full=1` when the base cannot be patched). The server answers for the installed version.
- **Static (`Config.Static`, every `file://` base):** read `<base>/v1/updates.json`, which lists the published steps. The device plans its own path: a patch chain from the installed release when one reaches the newest version and its base verifies, otherwise the newest full release. Any HTTPS static host or a USB directory works. A static feed naming another product, platform or channel is refused.

`device-update publish` writes a static feed:

- It copies the archive to `<out>/v1/<version>-full.<zip|tar.gz>`.
- It checks that the archive unpacks and that its `VERSION` matches.
- It signs the manifest and replaces `<out>/v1/updates.json`.
- It refuses a version that is not newer than the published one.

Upload the artifact first, then `updates.json`.

## Config-file CLI (non-Go products)

```sh
device-update --config /opt/app/update.json check|download|apply|status|request|version
device-update --config /opt/app/update.json rollback [VERSION]   # rejects the release it leaves
device-update --config /opt/app/update.json trial-boot           # call from the boot stub; never fails
device-update --config /opt/app/update.json trial-ok             # the release started; end the trial
```

```json
{
  "product": "table",
  "platform": "pi5",
  "channel": "stable",
  "root": "/opt/app",
  "feed": "https://updates.example.com/table",
  "feed_mode": "static",
  "public_key": "/opt/app/update.pub",
  "keep": 2,
  "trial_boots": 3,
  "hook_timeout_s": 120,
  "max_unpack_mb": 8192,
  "hooks": {
    "preflight": ["/opt/app/bin/idle"],
    "stop": ["/usr/bin/systemctl", "stop", "app.service"],
    "start": ["/usr/bin/systemctl", "start", "app.service"],
    "health": ["/opt/app/bin/healthy"],
    "committed": ["/opt/app/bin/committed"]
  }
}
```

Unknown fields are refused. `root` must be absolute.

### Hooks

Each hook is an argv array with an absolute program path. Hooks run without a shell, with cwd `/`, and with only these environment variables:

| Variable             | Value                                              |
| -------------------- | -------------------------------------------------- |
| `PATH`               | A fixed system path                                |
| `ROOT`               | The install root                                   |
| `VERSION`            | The release being moved to                         |
| `PREVIOUS`           | The release being left                             |
| `TARGET`             | `ROOT/vVERSION`                                    |
| `OPERATION`          | `download`, `apply` or `rollback` (preflight only) |
| `DEVICE_UPDATE_HOOK` | The hook's name                                    |

Feed values never reach argv. Versions reach the environment only after the version grammar has accepted them.

| Hook        | When                                                                                                  | Failure                                                                  |
| ----------- | ----------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------ |
| `preflight` | Before `download`, `apply` and `rollback`                                                             | Nothing runs; exit 69                                                    |
| `stop`      | Before `current` moves                                                                                | The install is abandoned; `start` restarts the old release               |
| `start`     | After the switch (before `health`), and after a rollback or failed switch for the release now current | Logged                                                                   |
| `health`    | With the new release current and started                                                              | `current` moves back, `stop` then `start` run, and the trial is restored |
| `committed` | After the release is accepted                                                                         | Reported; the switch stays                                               |

When a `health` hook is configured and passes, the trial ends at once. Without one, the trial stays open for `trial-boot`. After `trial_boots` starts without `trial-ok`, `trial-boot` moves `current` back and adds the failed release to `updates/rejected`.

### Exit status

| Code | Meaning                                    |
| ---- | ------------------------------------------ |
| 0    | Done                                       |
| 1    | Failed (the reason is in `status.json`)    |
| 2    | Usage error or bad config                  |
| 69   | Busy, or refused by preflight: nothing ran |
| 75   | Nothing to do                              |

## Go products

`engine.New(engine.Config{...})` returns an `*Updater` with these methods:

- `Check`, `Download`, `Apply`
- `Rollback(version, RollbackOptions{Force, Reject})`
- `Status`, `Request`
- `TrialBoot`, `TrialOK`
- `PruneReleases`, `RollbackTarget`, `PreviousRelease`
- `Lock`, `LockHeld`
- `InstallTree` and the `TreeInstall` contract, for a product's own content tier

Product behaviour plugs in through three points:

- **`Config.Hooks`:**
  - `FeedQuery` adds query parameters, such as an edition.
  - `CheckRelease` holds runtime requirements.
  - `Preflight`, `Stop`, `Health`, `Start` and `Committed` manage services around the switch.
  - `BeforeRollback` is a data-schema guard, bypassed by `Force`. `AfterRollback` runs after the switch back.
- **`Config.Tier`:** a second content tier, such as an asset bundle that uses the State's `assets*` fields.
- **`Config.Events`:** telemetry. `report.Reporter.Events()` is a ready implementation.

Configuration goes through `Config.Reason`, `Config.Name` and `Config.Logf`. The engine reads no environment variables. `ExitCode(err)` maps errors to the codes above.

## Reports

Package `report` turns failures and timings into reports an operator can read, with nothing private in them. The
queue, file names, envelope and payload format, caps and send rules are a fixed convention, so the updater and the apps
it updates (in Go or not) can share one queue folder.

**Writing.** A run writes nothing over the network. Each report is an envelope file in the queue folder, through a
`.tmp` and a rename:

- `Report(command, err, skip)`: an error, unless it is expected (offline, server 5xx/429, up to date, busy, refused by
  preflight; `Config.Expected` adds the product's own). Grouped by command and `Category` (`BadFeed`,
  `ChecksumMismatch`, `SignatureRefused`, `HTTP404`…; `Config.Category` names the product's own first).
- `Note(command, level, kind, message, skip)`, `Rollback(from, to)`, `Exit(app, status, known...)`: events that are not
  Go errors. `Exit` reports only a signal exit (128+), naming the app only when it is in `known`.
- `Recover(command)` (deferred) / `Panicked`: a fatal, unhandled event with the stack, then the panic continues.
- `StartCommand`, `EnterPhase` (or `Events()` for the engine), `Step`, `FinishCommand`: a transaction per command, a span
  per phase, sampled per environment (`DefaultSampleRates`) or continuing a fresh `trace-parent` hand-off.
- `Logf`/`KeepLog`: log lines at info and up, batched, within a per-run cap and a per-day budget (`log-budget`) shared
  with everything writing to the queue.

Each run writes each failure once and at most five events. The folder is held under 8 MiB (routine telemetry dropped
first, then telemetry kept with an error, then errors), and every drop is noted in `dropped`. Messages are scrubbed of
query strings, addresses, long keys and home folders and clipped to 300 bytes. Events carry no user, no IP
(`infer_ip: never`), no device id: only the release, environment, app and command tags, the stack, and an optional
device model.

**Sending.** `Send(dir, SendOptions)` posts the queue to the endpoint each envelope's DSN names (or a relay): errors
first, a batch per pass, keeping everything when offline, dropping what Sentry refuses, and honouring
`X-Sentry-Rate-Limits` and `Retry-After` across passes in `rate-limits`. `Status(dir, now)` describes the queue.

**Go products** build a `report.Config` (Dir, DSN, App, Release, Environment, plus SDK name, device model, log prefix
and the Expected/Category hooks) and pass `reporter.Events()` as `engine.Config.Events`. `report.Switch` is the usual
on/off rule (`CI`, an `off` or absolute-folder variable, on only on the device).

**Config-file products** add a `reports` block:

```json
"reports": {
  "dir": "/var/lib/app/reports",
  "dsn_file": "/opt/app/report.dsn",
  "app": "updater", "environment": "production", "device_model": "Raspberry Pi 5",
  "apps": ["projector"],
  "send": true,
  "endpoint": "https://relay.example.com/api/1/envelope/"
}
```

Exactly one of `dsn` and `dsn_file` is required; `dir` and `dsn_file` must be absolute; `enabled: false` turns the block
off. With it, `check`, `download`, `apply` and `rollback` report their failures and timings, `trial-boot` reports a
rollback, each of those sends one short pass when it ends (unless `send` is false), and these verbs exist:

```sh
device-update --config FILE report-exit APP STATUS   # a supervisor's: APP exited with STATUS (always exits 0)
device-update --config FILE report status            # the queue, as JSON
device-update --config FILE report flush             # one send pass; exit 1 when offline
```

`DEVICE_UPDATE_REPORTS=off` (or `CI` set) turns reports off for a run; an absolute folder there queues into it instead.

## Release tools

```sh
device-update keygen SECRET PUBLIC        # base64 seed (0600) + trust-list line; never overwrites
device-update keygen --public SECRET PUBLIC | --id PUBLIC | --id-secret SECRET
device-update sign --file SECRET FILE SIG # e.g. SHA256SUMS -> SHA256SUMS.sig
device-update verify --file TRUST FILE SIG | verify --manifest TRUST MANIFEST.json
device-update publish --key SECRET --archive A --version V --product P --platform X --channel C --out DIR
```

Secret keys may be the keygen seed or an OpenSSL PKCS#8 PEM (`openssl genpkey -algorithm ED25519`). Keep them off devices and out of repositories. Give each product its own key and trust list.

## Releasing and pinning

CI checks every pull request; release binaries are built by a maintainer with `release.sh`.

1. Commit and merge to `main`, then tag `vX.Y.Z` on that commit and push the tag.
2. Run `./release.sh vX.Y.Z --publish`. It:
   - runs `go vet ./...` and `go test -race ./...`;
   - builds `device-update-linux-arm64`, `-linux-amd64` and `-darwin-arm64` with `CGO_ENABLED=0 -trimpath` and `main.version` set to the tag, using the toolchain pinned in `go.mod`, so any machine reproduces the same bytes;
   - writes `dist/SHA256SUMS`;
   - with `--publish`, creates the GitHub release for the tag with `gh` and attaches the binaries, `releasekit.tar.gz` and `SHA256SUMS`.

Without `--publish`, `./release.sh` only builds `dist/`, so products can test before a release exists.

Products pin a tag together with the sha256 of each binary they ship, and refuse any binary whose hash differs. Go products may instead import `engine` through a `go.mod` pin and its `go.sum` checksum.

To upgrade:

1. Tag and publish a new version.
2. Review the diff.
3. Update the pin.
4. Rerun the product's updater suite.

No product secrets, feed clients or product content belong in this repository.

## Release kit

Each new release includes `releasekit.tar.gz` for the build machine. Pin its SHA-256 independently from the installed Go binary. After verification, unpack it in the product build directory. Host tools use Python 3.11+ with cryptography, POSIX sh, jq, curl, OpenSSL, shasum and authenticated gh and Wrangler CLIs. Use an isolated environment with these dependencies on PATH.

- Run `sh releasekit/fetch.sh pin.json dist/updater linux-arm64` with a JSON pin containing repo, tag and an assets map from platform to SHA-256. It verifies both host and device binaries by default.
- Sign with the Go CLI. Stage a static v1 full release in a fresh directory using the public key. The archive must contain a root VERSION file. Set extension to zip for ZIP packages.

```python
from pathlib import Path
from releasekit.artifacts import Product, stage

product = Product("reader", "linux-arm64", "stable", "org/reader", "reader-v", "Reader")
assets = stage(product, "1.2.3", Path("feed"), Path("update.pub"), Path("staged"))
```

- Use `artifacts.check_tag` and `artifacts.github_release` for a clean pushed tag. Run `sh releasekit/github.sh org/reader reader-v1.2.3 staged` to verify published assets. For private repository tests, `sh releasekit/draft.sh org/reader staged empty-directory` round-trips assets through a temporary draft and removes it.
- Configure Wrangler JSON with account_id, main pointing at worker.mjs, a dedicated D1 binding DB per product/platform/channel, a private R2 binding BUNDLES and vars PRODUCT, PLATFORM and CHANNEL. Apply schema.sql to D1, deploy the Worker and bind its HTTPS origin. Keep signing keys on the build machine.

```sh
sh releasekit/cloudflare.sh wrangler.json https://updates.example.org 1.2.3 staged test-device.sh
```

The test script receives a temporary candidate origin and should install and roll back on a test device. Candidate access expires after one hour and is revoked on exit. R2 retains uploaded bytes for retries. Append a promotion script as the final argument only when publishing. It receives the version and staged directory and must verify the tag and release assets before returning success. D1 rejects duplicate or older versions. Devices read /v1/updates.json and download bundles from the same Worker.

For debugging, configure `sources.SourceArchive` with the product's private Sentry project and file lists. Run `sh releasekit/go-symbols.sh binary output tag checkout org/project docker-image arm64` with Go, Docker, Sentry CLI and an image containing objcopy and cmp. Use a dash for org/project to verify without uploading.

Run `python3 -m unittest discover -s tests` and `node --test tests/worker.test.mjs` (Node 20+) alongside the Go tests.

## The name

_Servitor_ is Late Latin for a servant or attendant, from _servire_, to serve. The project takes the word from
[Warhammer 40,000](https://warhammer40k.fandom.com/wiki/Servitor), where a servitor is a mindless cyborg drone, part
flesh and part machine, programmed for one simple task that it carries out without tiring, questioning or
improvising: a reactor tended, a cargo hauled, a weapon calibrated. That is the job here too: a small program on the
device that does one thing, applying updates, exactly as its trust list and config allow, and nothing else. Unlike its
namesake, nobody was harmed in its making.

Warhammer 40,000 is a trademark of Games Workshop. servitor is not affiliated with or endorsed by Games Workshop.

## Contributing and security

See [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities privately, as [SECURITY.md](SECURITY.md) describes.

## License

[MIT](LICENSE)
