<!--
Guiding Principles:

Changelogs are for humans, not machines.
There should be an entry for every single version.
The same types of changes should be grouped.
Versions and sections should be linkable.
The latest version comes first.
The release date of each version is displayed.
Mention whether you follow Semantic Versioning.

Usage:

Change log entries are to be added to the Unreleased section under the
appropriate stanza (see below). Each entry should ideally include a tag and
the Github issue reference in the following format:

* (<tag>) \#<issue-number> message

The issue numbers will later be link-ified during the release process so you do
not have to worry about including a link manually, but you can if you wish.

Types of changes (Stanzas):

"Features" for new features.
"Improvements" for changes in existing functionality.
"Deprecated" for soon-to-be removed features.
"Bug Fixes" for any bug fixes.
"Client Breaking" for breaking Protobuf, gRPC and REST routes used by end-users.
"CLI Breaking" for breaking CLI commands.
"API Breaking" for breaking exported APIs used by developers building on SDK.
Ref: https://keepachangelog.com/en/1.0.0/
-->

# Changelog

## [Unreleased]

### Features

* Add `DAEMON_UPGRADE_BINARY_RETRY_INTERVAL` (`0` or `>= 1s`) to keep `cosmovisor` waiting and retrying until the upgrade binary is published or placed on disk.
* Support `-ldflags "-X main.version=..."` overrides in `cosmovisor version`, standalone GoReleaser releases for `linux`/`darwin` (`amd64`/`arm64`, dropping Windows builds), and multi-arch GHCR Docker images (`linux/amd64`, `linux/arm64`).

### Improvements

* [#23720](https://github.com/cosmos/cosmos-sdk/pull/23720) Get block height from db after node execution fails

### Bug Fixes

* [#23683](https://github.com/cosmos/cosmos-sdk/pull/23683) Replace `SigInt` with `SigTerm` to gracefully shutdown the process.
* [#26526](https://github.com/cosmos/cosmos-sdk/pull/26526) Buffer the `cmdDone` and `psChan` channels in `WaitForUpgradeOrExit` so the `cmd.Wait` / `Process.Wait` goroutines do not leak on the upgrade and shutdown-grace-timeout paths.
* Correct the help of `add-batch-upgrade`: `--upgrade-file` takes a headerless CSV file, not a JSON array, and the batch upgrade file is written to the data directory, not to the upgrade directory.
* Check the upgrade height after a daemon failure without writing to the CometBFT block store. The exception is a GoLevelDB store that a crash left with two journals: `cosmovisor` recovers it to read the height. Honor `db_backend` and `db_dir` for GoLevelDB and PebbleDB.
* Detect a replacement upgrade at an earlier height when a pending manual plan reuses the running upgrade's name.
* Support `--unsafe-skip-upgrades` with `=`, comma-separated values, and repeated flags.
* Leave the app running when the height of the upgrade plan in `upgrade-info.json` is given in `--unsafe-skip-upgrades`. Before, a restart with this flag after a halt at that height stopped the app again and exited with code 0.
* Fail the upgrade when the `pre-upgrade` command of the application cannot be run or ends with an exit code other than `0`, `1` or `31`. Before, such a result was logged as `pre-upgrade successful` and the upgrade continued.
* Cancel in-flight `<daemon> status` probes and wait for the file watcher goroutine on stop.
* Refresh the watcher's current binary across upgrades and wait for killed app processes to exit before starting upgrade steps.
* Avoid panicking on partial `upgrade-info.json` writes, fix the empty-file retry loop, and ignore stderr in `<daemon> status`.
* Register Viper defaults for all config keys in `GetConfigFromFile` so minimal `config.toml` files do not panic on a zero poll interval, reject negative durations, and honor environment overrides.
* Atomically write `upgrade-info.json` (including in `BatchUpgradeWatcher`, `add-upgrade`, and `upgrade-info.json.batch` in `add-batch-upgrade`) and `add-upgrade` binaries with fsync before atomically swapping the `current` symlink, preventing symlink loss on crashes and restarts and failing instead of silently downgrading a broken `current` link to `genesis`.
* Unify `SIGINT`/`SIGTERM`/`SIGQUIT` handling under one process-wide context (forwarding repeated signals) across app runs, relaunches, `BatchUpgradeWatcher`, atomic unique same-day data backups (with mid-file cancellation and stale temp cleanup), `DAEMON_RESTART_DELAY`, and pre-upgrade child processes.
* Stage upgrade downloads for `run` and `prepare-upgrade` in unique `upgrades/%download-*` directories using a single-pass, context-aware, timeout-bounded downloader that enforces `DAEMON_DOWNLOAD_MUST_HAVE_CHECKSUM` on selected binary URLs, enables `.netrc` safely when present, avoids double-downloading archives, disables keep-alive pooling across retries, rejects symlinked `bin/` or daemon binaries in extracted archives and local copies, and checks for non-empty binaries.
* Normalize upgrade names to lower case in `prepare-upgrade` unless `COSMOVISOR_DISABLE_RECASE=true`.
* Make `prepare-upgrade` compare an installed executable with the scheduled download and report a mismatch without replacing the local file.
* Ensure the upgrade binary is in place before running backups and hooks, and run app `pre-upgrade` before switching `current`.
* Allow copy-on-write backups on supported filesystems. Compare the backup with the node data only when retrying a failed upgrade. Reuse a matching backup instead of making a full copy on every retry. Reject changed `start` arguments before the old daemon can modify the data.
* Keep manual upgrade plans readable by the service user when root schedules or reschedules an upgrade. Preserve permissions when reinstalling an identical, usable plan so backup verification can succeed. Warn if permissions prevent the service from reading the plan.
* Warn when backups copy links instead of external data. A failed upgrade with linked data can require operator intervention before retrying. Document how to resume a manual upgrade without starting the old daemon.

## v1.7.1 - 2025-01-12

### Bug Fixes

* [#23652](https://github.com/cosmos/cosmos-sdk/pull/23652) Fix issue with wrong directory placement when using `prepare-upgrade` for non archive.
* [#23653](https://github.com/cosmos/cosmos-sdk/pull/23653) Remove duplicate binary downloads during auto-download process

## v1.7.0 - 2024-11-18

### Features

* [#21790](https://github.com/cosmos/cosmos-sdk/pull/21790) Add `add-batch-upgrade` command.
* [#21972](https://github.com/cosmos/cosmos-sdk/pull/21972) Add `prepare-upgrade` command
* [#21932](https://github.com/cosmos/cosmos-sdk/pull/21932) Add `cosmovisor show-upgrade-info` command to display the upgrade-info.json into stdout.

### Improvements

* [#21891](https://github.com/cosmos/cosmos-sdk/pull/21891) create `current` symlink as relative
* [#21462](https://github.com/cosmos/cosmos-sdk/pull/21462) Pass `stdin` to binary.
  
### Bug Fixes

* [#22528](https://github.com/cosmos/cosmos-sdk/pull/22528) Fix premature upgrades on restarting cosmovisor.

## v1.6.0 - 2024-08-12

## Improvements

* Bump `cosmossdk.io/x/upgrade` to v0.1.4 (including go-getter vulnerability fix)
* [#19995](https://github.com/cosmos/cosmos-sdk/pull/19995):
    * `init command` writes the configuration to the config file only at the default path `DAEMON_HOME/cosmovisor/config.toml`.
    * Provide `--cosmovisor-config` flag with value as args to provide the path to the configuration file in the `run` command. `run --cosmovisor-config <path> (other cmds with flags) ...`.
    * Add `--cosmovisor-config` flag to provide `config.toml` path to the configuration file in root command used by `add-upgrade` and `config` subcommands.
    * `config command` now displays the configuration from the config file if it is provided. If the config file is not provided, it will display the configuration from the environment variables.

## Bug Fixes

* [#20062](https://github.com/cosmos/cosmos-sdk/pull/20062) Fixed cosmovisor add-upgrade permissions
* [#20585](https://github.com/cosmos/cosmos-sdk/pull/20585) Always parse stdout and stderr
* [#20585](https://github.com/cosmos/cosmos-sdk/pull/20585) Pass right home to command `status`
* [#20585](https://github.com/cosmos/cosmos-sdk/pull/20585) Fix upgrades applied automatically (check two casing of sync_info)

## v1.5.0 - 2023-07-17

## Features

* [#16413](https://github.com/cosmos/cosmos-sdk/issues/16413) Add `cosmovisor add-upgrade` command to manually add an upgrade to cosmovisor.
* [#16573](https://github.com/cosmos/cosmos-sdk/pull/16573) Extend `cosmovisor` configuration with new log format options.
* [#16550](https://github.com/cosmos/cosmos-sdk/pull/16550) Add COSMOVISOR_CUSTOM_PREUPGRADE to cosmovisor to execute custom pre-upgrade scripts (separate from daemon `pre-upgrade` command).
* [#16963](https://github.com/cosmos/cosmos-sdk/pull/16963) Add DAEMON_SHUTDOWN_GRACE to send interrupt and wait before sending kill.
* [#15361](https://github.com/cosmos/cosmos-sdk/pull/15361) Add `cosmovisor config` command to display the configuration used by cosmovisor.

## Improvements

* [#16919](https://github.com/cosmos/cosmos-sdk/pull/16919) Add COSMOVISOR_DISABLE_RECASE to cosmovisor to disable automatic case change for plan name.
* [#14881](https://github.com/cosmos/cosmos-sdk/pull/14881) Refactor Cosmovisor to use `x/upgrade` validation logic.
* [#14881](https://github.com/cosmos/cosmos-sdk/pull/14881) Refactor Cosmovisor to depend only on the `x/upgrade` module.
* [#15362](https://github.com/cosmos/cosmos-sdk/pull/15362) Allow disabling Cosmovisor logs.

## v1.4.0 - 2022-10-23

### API Breaking Changes

* [#13603](https://github.com/cosmos/cosmos-sdk/pull/13603) Rename cosmovisor package to `cosmossdk.io/tools/cosmovisor`.

## v1.3.0 - 2022-09-11

### Improvements

* [#12921](https://github.com/cosmos/cosmos-sdk/pull/12918) Add documentation about expected plan path name.
* [#12918](https://github.com/cosmos/cosmos-sdk/pull/12918) Automatically set version using module version.

### Bug Fixes

* [#13221](https://github.com/cosmos/cosmos-sdk/pull/13221) Fix `go install`.

## v1.2.0 - 2022-07-26

### Features

* [\#12464](https://github.com/cosmos/cosmos-sdk/pull/12464) Create the `cosmovisor init` command.
* [\#12188](https://github.com/cosmos/cosmos-sdk/pull/12188) Add a `DAEMON_RESTART_DELAY` for allowing a node operator to define a delay between the node halt (for upgrade) and backup.
* [\#11823](https://github.com/cosmos/cosmos-sdk/pull/11823) Refactor `cosmovisor` CLI to use `cobra`.
* [\#11731](https://github.com/cosmos/cosmos-sdk/pull/11731) `cosmovisor version -o json` returns the cosmovisor version and the result of `simd --output json --long` in one JSON object.

### Bug Fixes

* [\#12005](https://github.com/cosmos/cosmos-sdk/pull/12005) Fix cosmovisor binary usage for pre-upgrade

### CLI Breaking Changes

* [\#12188](https://github.com/cosmos/cosmos-sdk/pull/12188) Remove the possibility to set a time with only a number. `DAEMON_POLL_INTERVAL` env variable now only supports a duration (e.g. `100ms`, `30s`, `20m`).

## v1.1.0 - 2022-02-10

### Features

* [\#10285](https://github.com/cosmos/cosmos-sdk/pull/10316) Added `run` command to run the associated app.
* [\#10649](https://github.com/cosmos/cosmos-sdk/pull/10649) Customize backup directory. Added new env variable: `DAEMON_DATA_BACKUP_DIR`. If it is set, cosmovisor will backup the app data in `DAEMON_DATA_BACKUP_DIR` before running the update.

### Deprecated

* [\#10285](https://github.com/cosmos/cosmos-sdk/pull/10316) Running `cosmovisor` without the `run` argument.

### Bug Fixes

* [\#10458](https://github.com/cosmos/cosmos-sdk/pull/10458) Fix version when using 'go install github.com/cosmos/cosmos-sdk/cosmovisor/cmd/cosmovisor@v1.0.0' to install cosmovisor.

## v1.0.0 - 2021-09-30

### Features

* [\#8590](https://github.com/cosmos/cosmos-sdk/pull/8590) File watcher for cosmovisor. Instead of parsing logs from stdin and stderr, we watch the `<DAEMON_HOME>/data/upgrade-info.json` file updates using polling mechanism.
* [\#9999](https://github.com/cosmos/cosmos-sdk/pull/10103) Added `version` command that returns the cosmovisor version and the application version.
* [\#9973](https://github.com/cosmos/cosmos-sdk/pull/10056) Added support for pre-upgrade command in Cosmovisor to be called before the binary is upgraded. Added new environmental variable `DAEMON_PREUPGRADE_MAX_RETRIES` that holds the maximum number of times to reattempt pre-upgrade before failing.
* [\#10126](https://github.com/cosmos/cosmos-sdk/pull/10229) Added `help`.

### Improvements

* [\#10018](https://github.com/cosmos/cosmos-sdk/pull/10018) Strict boolean argument parsing: cosmovisor will fail if user will not set correctly a boolean variable. Correct values are: "true", "false", "" (not setting) - all case not sensitive.
* [\#10036](https://github.com/cosmos/cosmos-sdk/pull/10036) Improve logs when downloading the binary.
* [\#10217](https://github.com/cosmos/cosmos-sdk/pull/10217) Replacing logging to use zerolog.

### CLI Breaking

* [\#10128](https://github.com/cosmos/cosmos-sdk/pull/10128) Change default value of `DAEMON_RESTART_AFTER_UPGRADE` to `true`.

## v0.1.0 - 2021-08-06

This is the first release and we started this changelog on 2021-07-01. See the [README](https://github.com/cosmos/cosmos-sdk/blob/release/cosmovisor/v0.1.x/cosmovisor/CHANGELOG.md) file for the full list of features.

## Features

* [\#9652](https://github.com/cosmos/cosmos-sdk/pull/9652) Add backup option for cosmovisor.
