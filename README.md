# XRPL EVM Cosmovisor

This repository is the XRPL EVM fork of Cosmos SDK's [`cosmovisor`](https://github.com/cosmos/cosmos-sdk/tree/main/tools/cosmovisor), maintained as a standalone repository and adapted for XRPL EVM node operations. In addition to upstream functionality, it includes upgrade binary retry waiting (`DAEMON_UPGRADE_BINARY_RETRY_INTERVAL`), staged atomic downloads with HTTP timeouts and checksum enforcement, safer upgrade ordering, unified stop signal handling, and standalone GoReleaser releases.

`cosmovisor` is a process manager for Cosmos SDK application binaries that automates application binary switch at chain upgrades.
It polls the `upgrade-info.json` file that is created by the x/upgrade module at upgrade height, and then can automatically download the new binary, stop the current binary, switch from the old binary to the new one, and finally restart the node with the new binary.

* [Design](#design)
* [Contributing](#contributing)
* [Setup](#setup)
    * [Installation](#installation)
    * [Docker](#docker)
    * [Command Line Arguments And Environment Variables](#command-line-arguments-and-environment-variables)
    * [Folder Layout](#folder-layout)
* [Usage](#usage)
    * [Initialization](#initialization)
    * [Detecting Upgrades](#detecting-upgrades)
    * [Adding Upgrade Binary](#adding-upgrade-binary)
    * [Auto-Download](#auto-download)
    * [Waiting for the Upgrade Binary](#waiting-for-the-upgrade-binary)
    * [Preparing for an Upgrade](#preparing-for-an-upgrade)

## Design

Cosmovisor is designed to be used as a wrapper for a `Cosmos SDK` app:

* it will pass arguments to the associated app (configured by `DAEMON_NAME` env variable).
  Running `cosmovisor run arg1 arg2 ....` will run `app arg1 arg2 ...`;
* it will manage an app by restarting and upgrading if needed;
* it is configured using environment variables, not positional arguments.

*Note: If new versions of the application are not set up to run in-place store migrations, migrations will need to be run manually before restarting `cosmovisor` with the new binary. For this reason, we recommend applications adopt in-place store migrations.*

> [!TIP]
> Only the latest version of cosmovisor is actively developed/maintained.

> [!WARNING]
> Versions prior to v1.0.0 have a vulnerability that could lead to a DOS. Please upgrade to the latest version.

## Contributing

This repository is a standalone fork of Cosmos SDK `cosmovisor`, with development targeting `main`.

Releases are tagged using the format `vA.B.C-xrplevm.N` (e.g. `v1.7.3-xrplevm.1`), and release candidates append `-rc.N`.

## Setup

### Installation

You can download prebuilt binaries from the [GitHub releases](https://github.com/xrplevm/xrplevm-cosmovisor/releases).

To install with Go, specify a release tag:

```shell
go install github.com/xrplevm/xrplevm-cosmovisor/cmd/cosmovisor@v1.7.3-xrplevm.1
```

Run `cosmovisor version` to check the cosmovisor version.

Alternatively, for building from source, simply run `make cosmovisor`. The binary will be located in the repository root.

> [!NOTE]
> Release binaries and `go install` builds embed the `cosmovisor` version automatically. Building from source with `make cosmovisor` does not set a release version unless built with `-ldflags "-X main.version=<version>"`.

### Docker

Multi-arch container images (`linux/amd64`, `linux/arm64`) are published to GHCR on each release:

```shell
docker pull ghcr.io/xrplevm/xrplevm-cosmovisor:v1.7.3-xrplevm.1
```

Each release publishes `:<tag>` (and `:latest` unless marked as a prerelease). The image uses `debian:trixie-slim` with `ca-certificates`, `curl`, `jq`, `lz4`, `procps`, `tar`, `unzip`, and `wget` (glibc runtime for CGO-linked node binaries plus shell, archive, and inspection tools for manual upgrades and `COSMOVISOR_CUSTOM_PREUPGRADE` scripts), places `cosmovisor` at `/usr/local/bin/cosmovisor` with `ENTRYPOINT ["cosmovisor"]`, and appends `/root/.exrpd/cosmovisor/current/bin` to `PATH` so you can run `exrpd` directly inside the container (for example, `docker exec node exrpd status`).

Example `docker-compose.yml` service mounting the node data directory:

```yaml
services:
  node:
    image: ghcr.io/xrplevm/xrplevm-cosmovisor:v1.7.3-xrplevm.1
    container_name: node
    restart: always
    command: ["run", "start"]
    environment:
      DAEMON_NAME: exrpd
      DAEMON_HOME: /root/.exrpd
      DAEMON_ALLOW_DOWNLOAD_BINARIES: "true"
      DAEMON_DOWNLOAD_MUST_HAVE_CHECKSUM: "false"
      DAEMON_RESTART_AFTER_UPGRADE: "true"
      DAEMON_UPGRADE_BINARY_RETRY_INTERVAL: "5s"
    volumes:
      - /mnt/full-history-0/.exrpd:/root/.exrpd
    ports:
      - "26656:26656"
      - "26657:26657"
      - "9090:9090"
      - "1317:1317"
      - "26660:26660"
```

Because the image ships only `cosmovisor` (no application binary or validator keys), place the initial binary in `$DAEMON_HOME/cosmovisor/genesis/bin/$DAEMON_NAME` (or run `cosmovisor init <path>`) once before the first start.

The example sets `DAEMON_DOWNLOAD_MUST_HAVE_CHECKSUM` to `"false"` because some XRPL EVM upgrade plans omit checksums. Cosmovisor still verifies any checksum in the download URL. Set it to `"true"` if every upgrade your node needs to download includes a checksum.

### Command Line Arguments And Environment Variables

The first argument passed to `cosmovisor` is the action for `cosmovisor` to take. Options are:

* `help`, `--help`, or `-h` - Output `cosmovisor` help information and check your `cosmovisor` configuration.
* `init` - Initialize the `cosmovisor` folder structure and copy the genesis binary into place.
* `run` - Run the configured binary using the rest of the provided arguments.
* `version` - Output the `cosmovisor` version and also run the binary with the `version` argument.
* `config` - Display the current `cosmovisor` configuration, that means displaying the environment variables value that `cosmovisor` is using.
* `add-upgrade` - Add an upgrade manually to `cosmovisor`. This command allows you to easily add the binary corresponding to an upgrade in cosmovisor.
* `add-batch-upgrade` - Add multiple upgrade binaries in a single command.
* `show-upgrade-info` - Display the contents of the current `upgrade-info.json` file.
* `prepare-upgrade` - Query the chain over gRPC for the scheduled upgrade plan and pre-download the upgrade binary.

All arguments passed to `cosmovisor run` will be passed to the application binary (as a subprocess). `cosmovisor` will return `/dev/stdout` and `/dev/stderr` of the subprocess as its own. For this reason, `cosmovisor run` cannot accept any command-line arguments other than those available to the application binary.

`cosmovisor` reads its configuration from environment variables, or its configuration file (use `--cosmovisor-config <path>`):

* `DAEMON_HOME` is the location where the `cosmovisor/` directory is kept that contains the genesis binary, the upgrade binaries, and any additional auxiliary files associated with each binary (e.g. `$HOME/.gaiad`, `$HOME/.regend`, `$HOME/.simd`, etc.).
* `DAEMON_NAME` is the name of the binary itself (e.g. `gaiad`, `regend`, `simd`, etc.).
* `DAEMON_ALLOW_DOWNLOAD_BINARIES` (*optional*), if set to `true`, will enable auto-downloading of new binaries (for security reasons, this is intended for full nodes rather than validators). By default, `cosmovisor` will not auto-download new binaries.
* `DAEMON_DOWNLOAD_MUST_HAVE_CHECKSUM` (*optional*, default = `false`), if `true` cosmovisor will require that a checksum is provided in the upgrade plan for the binary to be downloaded. If `false`, cosmovisor will not require a checksum to be provided, but still check the checksum if one is provided.
* `DAEMON_RESTART_AFTER_UPGRADE` (*optional*, default = `true`), if `true`, restarts the subprocess with the same command-line arguments and flags (but with the new binary) after a successful upgrade. Otherwise (`false`), `cosmovisor` stops running after an upgrade and requires the system administrator to manually restart it. Note restart is only after the upgrade and does not auto-restart the subprocess after an error occurs.
* `DAEMON_RESTART_DELAY` (*optional*, default none), allow a node operator to define a delay between the node halt (for upgrade) and upgrade preparation by the specified time. The value must be a duration (e.g. `1s`).
* `DAEMON_SHUTDOWN_GRACE` (*optional*, default none), if set, send `SIGTERM` to binary and wait the specified time to allow for cleanup/cache flush to disk before sending the kill signal. The value must be a duration (e.g. `1s`).
* `DAEMON_UPGRADE_BINARY_RETRY_INTERVAL` (*optional*, default none), if set to a nonzero duration (`>= 1s`, e.g. `5s`), `cosmovisor` keeps running when the upgrade binary is not yet available at the upgrade height and retries at this interval until the binary is in place. See [Waiting for the Upgrade Binary](#waiting-for-the-upgrade-binary). Set to `0` to turn it off.
* `DAEMON_POLL_INTERVAL` (*optional*, default 300 milliseconds), is the interval length for polling the upgrade plan file. The value must be a duration (e.g. `1s`).
* `DAEMON_DATA_BACKUP_DIR` option to set a custom backup directory. If not set, `DAEMON_HOME` is used.
* `UNSAFE_SKIP_BACKUP` (defaults to `false`), if set to `true`, upgrades directly without performing a backup. Otherwise (`false`, default) backs up the data before trying the upgrade. The default value of false is useful and recommended in case of failures and when a backup needed to rollback. We recommend using the default backup option `UNSAFE_SKIP_BACKUP=false`.
* `DAEMON_PREUPGRADE_MAX_RETRIES` (defaults to `0`). The maximum number of times to call [`pre-upgrade`](https://docs.cosmos.network/main/build/building-apps/app-upgrade#pre-upgrade-handling) in the application after exit status of `31`. After the maximum number of retries, Cosmovisor fails the upgrade.
* `DAEMON_GRPC_ADDRESS` (*optional*, default `localhost:9090`), the gRPC endpoint used by `prepare-upgrade` and the batch upgrade watcher to query the node.
* `COSMOVISOR_DISABLE_LOGS` (defaults to `false`). If set to true, this will disable Cosmovisor logs (but not the underlying process) completely. This may be useful, for example, when a Cosmovisor subcommand you are executing returns a valid JSON you are then parsing, as logs added by Cosmovisor make this output not a valid JSON.
* `COSMOVISOR_COLOR_LOGS` (defaults to `true`). If set to true, this will colorise Cosmovisor logs (but not the underlying process).
* `COSMOVISOR_TIMEFORMAT_LOGS` (defaults to `kitchen`). If set to a value (`layout|ansic|unixdate|rubydate|rfc822|rfc822z|rfc850|rfc1123|rfc1123z|rfc3339|rfc3339nano|kitchen`), this will add timestamp prefix to Cosmovisor logs (but not the underlying process).
* `COSMOVISOR_CUSTOM_PREUPGRADE` (defaults to ``).  If set, this will run $DAEMON_HOME/cosmovisor/$COSMOVISOR_CUSTOM_PREUPGRADE prior to upgrade with the arguments [ upgrade.Name, upgrade.Height ].  Executes a custom script (separate and prior to the chain daemon pre-upgrade command). The script runs after the upgrade binary is in place and the backup is done, so it cannot install the binary. To install it, use `add-upgrade`, `prepare-upgrade` or `DAEMON_ALLOW_DOWNLOAD_BINARIES`
* `COSMOVISOR_DISABLE_RECASE` (defaults to `false`).  If set to true, the upgrade directory will be expected to match the upgrade plan name without any case changes

### Folder Layout

`$DAEMON_HOME/cosmovisor` is expected to belong completely to `cosmovisor` and the subprocesses that are controlled by it. The folder content is organized as follows:

```text
.
├── current -> genesis or upgrades/<name>
├── genesis
│   └── bin
│       └── $DAEMON_NAME
└── upgrades
│   └── <name>
│       ├── bin
│       │   └── $DAEMON_NAME
│       └── upgrade-info.json
└── preupgrade.sh (optional)
```

The `cosmovisor/` directory includes a subdirectory for each version of the application (i.e. `genesis` or `upgrades/<name>`). Within each subdirectory is the application binary (i.e. `bin/$DAEMON_NAME`) and any additional auxiliary files associated with each binary. `current` is a symbolic link to the currently active directory (i.e. `genesis` or `upgrades/<name>`). The `name` variable in `upgrades/<name>` is the lowercased URI-encoded name of the upgrade as specified in the upgrade module plan. Note that upgrade name paths are normalized to lowercase: for instance, `MyUpgrade` is normalized to `myupgrade`, and its path is `upgrades/myupgrade`.

Please note that `$DAEMON_HOME/cosmovisor` only stores the *application binaries*. The `cosmovisor` binary itself can be stored in any typical location (e.g. `/usr/local/bin`). The application will continue to store its data in the default data directory (e.g. `$HOME/.simapp`) or the data directory specified with the `--home` flag. `$DAEMON_HOME` is dependent of the data directory and must be set to the same directory as the data directory, you will end up with a configuration like the following:

```text
.simapp
├── config
├── data
└── cosmovisor
```

## Usage

The system administrator is responsible for:

* installing the `cosmovisor` binary
* configuring the host's init system (e.g. `systemd`, `launchd`, etc.)
* appropriately setting the environmental variables
* creating the `<DAEMON_HOME>/cosmovisor` directory
* creating `<DAEMON_HOME>/cosmovisor/genesis/bin` and placing the genesis `<DAEMON_NAME>` executable there
* for manual upgrades only, creating `<DAEMON_HOME>/cosmovisor/upgrades/<name>/bin` and placing the new `<DAEMON_NAME>` executable there.

`cosmovisor` will set the `current` link to point to `genesis` at first start (i.e. when no `current` link exists) and then handle switching binaries at the correct points in time so that the system administrator can prepare days in advance and relax at upgrade time.

In order to support downloadable binaries, a tarball for each upgrade binary will need to be packaged up and made available through a canonical URL. Additionally, a tarball that includes the genesis binary and all available upgrade binaries can be packaged up and made available so that all the necessary binaries required to sync a fullnode from start can be easily downloaded.

The `DAEMON` specific code and operations (e.g. cometBFT config, the application db, syncing blocks, etc.) all work as expected. The application binaries' directives such as command-line flags and environment variables also work as expected.

### Initialization

The `cosmovisor init <path to executable>` command creates the folder structure required for using cosmovisor.

It does the following:

* creates the `<DAEMON_HOME>/cosmovisor` folder if it doesn't yet exist
* creates the `<DAEMON_HOME>/cosmovisor/genesis/bin` folder if it doesn't yet exist
* copies the provided executable file to `<DAEMON_HOME>/cosmovisor/genesis/bin/<DAEMON_NAME>`
* creates the `current` link, pointing to the `genesis` folder

It uses the `DAEMON_HOME` and `DAEMON_NAME` environment variables for folder location and executable name.

The `cosmovisor init` command is specifically for initializing cosmovisor, and should not be confused with a chain's `init` command (e.g. `cosmovisor run init`).

### Detecting Upgrades

`cosmovisor` is polling the `$DAEMON_HOME/data/upgrade-info.json` file for new upgrade instructions. The file is created by the x/upgrade module in `BeginBlocker` when an upgrade is detected and the blockchain reaches the upgrade height.
The following heuristic is applied to detect the upgrade:

* When starting, `cosmovisor` doesn't know much about currently running upgrade, except the binary which is `current/bin/`. It tries to read the `current/upgrade-info.json` file to get information about the current upgrade name.
* If neither `cosmovisor/current/upgrade-info.json` nor `data/upgrade-info.json` exist, then `cosmovisor` will wait for `data/upgrade-info.json` file to trigger an upgrade.
* If `cosmovisor/current/upgrade-info.json` doesn't exist but `data/upgrade-info.json` exists, then `cosmovisor` assumes that whatever is in `data/upgrade-info.json` is a valid upgrade request. In this case `cosmovisor` tries immediately to make an upgrade according to the `name` attribute in `data/upgrade-info.json`.
* Otherwise, `cosmovisor` watches `upgrade-info.json` for a new plan. If a manual plan reuses the running upgrade's name at a later height, `cosmovisor` waits for that height. If another plan replaces it, `cosmovisor` checks the replacement's height instead.
* If the height in `data/upgrade-info.json` is given to the app with `--unsafe-skip-upgrades`, `cosmovisor` leaves the app running. The file stays on disk after the skip. If you start the node later without the flag, `cosmovisor` tries the skipped upgrade. Before you start without the flag, stop the node and read `data/upgrade-info.json`. Remove it only if it still has the name and the height of the skipped plan: a batch upgrade or `add-upgrade` can replace it with a different plan.

When the upgrade mechanism is triggered, `cosmovisor` will:

1. verify that `cosmovisor/upgrades/<name>/bin/$DAEMON_NAME` is ready (or, if `DAEMON_ALLOW_DOWNLOAD_BINARIES` is enabled, stage and atomically move the downloaded binary into `cosmovisor/upgrades/<name>`, retrying when `DAEMON_UPGRADE_BINARY_RETRY_INTERVAL` is set);
2. back up the data directory unless `UNSAFE_SKIP_BACKUP=true`;
3. run `COSMOVISOR_CUSTOM_PREUPGRADE` (if set) and the staged binary's `pre-upgrade` command;
4. atomically save `data/upgrade-info.json` to `cosmovisor/upgrades/<name>/upgrade-info.json` and swap the `current` symbolic link to `upgrades/<name>`.

### Retrying an Upgrade After a Backup

On Linux, `DAEMON_HOME/data` and the backup can share unchanged blocks if both are on the same filesystem and it supports cloning (for example, Btrfs). Otherwise, allow space for a full copy. `cosmovisor` does not verify the backup on the first attempt.

Network filesystems such as NFS are not tested as a backup location. On NFS, `cosmovisor` may be unable to lock its temporary copy. It then keeps the `.data-backup-tmp-*` directories of interrupted backups. Check how your setup behaves, and remove those directories by hand when no backup is running.

If the upgrade fails after a backup but before `current` changes, fix the error and restart `cosmovisor` with the same command and settings. For the same plan, `cosmovisor` resumes without starting the old daemon. It compares the backup with `DAEMON_HOME/data`, including file contents, permissions, and symbolic links. It rejects hard-linked backup files. A match proves that the trees agree now, not that neither has changed since the backup. It then runs the pre-upgrade steps again. Hooks must be safe to repeat.

Use the exact `start` arguments from the failed run, in the same order. Even adding `--home` with the same path changes the command. If the arguments differ, `cosmovisor` stops before it starts the old daemon. You can still run `version` and `status`. If you cannot use the original arguments, follow the recovery steps below. `start` also stops if a pending backup record exists and `data/upgrade-info.json` is unreadable or invalid. Correct the file and retry.

If `data` or a database is a symbolic link, see [Backups with symbolic links](#backups-with-symbolic-links) before retrying.

If verification fails, stop automatic restarts. Keep the original backup and check the node's data and backup location. Restore the expected backup or settings if possible. Do not roll back validator signing state.

> [!WARNING]
> Without the pending backup record, `cosmovisor` starts the old daemon before it takes a new backup. For a manual upgrade scheduled with `--upgrade-height`, the old daemon can process more blocks. If the node must stay at the upgrade height, keep it stopped and leave the record in place.

Only if it is safe to run the old daemon and back up the current data, move the `cosmovisor/.pending-backup-*` file named in the error aside. Restart `cosmovisor` to make a new backup.

### Backups with symbolic links

`cosmovisor` copies links, not their targets. If `data` itself is a link, the backup is just a link. The first upgrade attempt still runs. Unlike a fresh start on earlier versions, a retry after a failed or interrupted pre-upgrade step stops if the backup is not a real directory or a link cannot resolve within each tree. Relative links that resolve inside both trees work.

With backups enabled, `start` warns about the first such link at `data` or directly below it. The backup also checks nested links. Take a separate snapshot of external data at the upgrade height before any hook can change it. For example, make this the first step of `COSMOVISOR_CUSTOM_PREUPGRADE`. Stop the hook if the snapshot fails. On retry, keep the original snapshot instead of overwriting it.

Prefer a real directory or a persistent bind mount of a readable subdirectory, not the volume root (the service may not be able to read `lost+found`). Allow space for a full copy across filesystems. With systemd, configure the mount and add `RequiresMountsFor=` with its absolute path to the service. Check that the expected volume is mounted before starting the node.

To resume a manual upgrade **without starting the old daemon**:

1. Stop the service and automatic restarts. Confirm that `current` still points to the old binary. Keep the pending record named in the error, `data/upgrade-info.json` and the validator's latest signing state.
2. Verify that the failed step did not change the data. Otherwise, restore the database from an independent snapshot at that height. Never roll back signing state. If you cannot verify or restore the data, keep the node stopped.
3. Replace external links with real directories containing the verified data or bind mount those directories in place. Check that the service user can read them.
4. Move the link-only or incomplete backup aside, not the pending record. As the service user, make an independent copy at the exact `directory` path in that record. For example, on Linux, set `backup` to that now absent path outside `data` and run `cp -a --no-preserve=links -- "$DAEMON_HOME/data" "$backup"`. Do not use hard links. If the copy fails, move the partial copy aside before trying again.
5. Fix the failed step. Restart with the same command and settings. Check for `reusing verified backup`, the new `current` target and advancing blocks before enabling automatic restarts.

### Adding Upgrade Binary

`cosmovisor` has an `add-upgrade` command that allows to easily link a binary to an upgrade. It creates a new folder in `cosmovisor/upgrades/<name>` and copies the provided executable file to `cosmovisor/upgrades/<name>/bin/<DAEMON_NAME>`.

Using the `--upgrade-height` flag allows to specify at which height the binary should be switched, without going via a governance proposal.
This enables support for an emergency coordinated upgrades where the binary must be switched at a specific height, but there is no time to go through a governance proposal.

Run `add-upgrade` as the service user so the node can write to the upgrade directory. `--upgrade-height` and `add-batch-upgrade` write new or changed manual plans with mode `0644`. If you run it as root, `cosmovisor` keeps the existing non-root owner of the plan or batch file, or uses the owner of `DAEMON_HOME/data`. It does not change the owner of the upgrade directory.

If you reinstall the binary with `--force` and repeat `--upgrade-height`, `cosmovisor` preserves the permissions of a byte-for-byte identical, usable plan. For example, when root transfers an existing `0755` plan to the service user, the mode stays `0755` so that it still matches the pending backup.

If the service cannot read the plan or its content is invalid, `cosmovisor` logs a warning and keeps polling. Correct the plan or its permissions before the scheduled height. If scheduling fails after the binary was installed, check the existing plan and binary before retrying. To replace only the binary, omit `--upgrade-height` so the plan and its permissions stay unchanged.

> [!WARNING]
> `--upgrade-height` creates an `upgrade-info.json` file. This means if a chain upgrade via governance proposal is executed before the specified height with `--upgrade-height`, the governance proposal will overwrite the `upgrade-info.json` plan created by `add-upgrade --upgrade-height <height>`.
> Take this into consideration when using `--upgrade-height`.

### Auto-Download

Generally, `cosmovisor` requires that the system administrator place all relevant binaries on disk before the upgrade happens. However, for people who don't need such control and want an automated setup (maybe they are syncing a non-validating fullnode and want to do little maintenance), there is another option.

**NOTE: we don't recommend using auto-download** because it doesn't verify in advance if a binary is available. If there will be any issue with downloading a binary, the cosmovisor will stop and won't restart the app (which could lead to a chain halt), unless `DAEMON_UPGRADE_BINARY_RETRY_INTERVAL` is set (see [Waiting for the Upgrade Binary](#waiting-for-the-upgrade-binary)).

If `DAEMON_ALLOW_DOWNLOAD_BINARIES` is set to `true`, and no local binary can be found when an upgrade is triggered, `cosmovisor` will attempt to download and install the binary itself based on the instructions in the `info` attribute in the `data/upgrade-info.json` file. The file is constructed by the x/upgrade module and contains data from the upgrade `Plan` object. The `Plan` has an info field that is expected to have one of the following two valid formats to specify a download:

1. Store an os/architecture -> binary URI map in the upgrade plan info field as JSON under the `"binaries"` key. For example:

    ```json
    {
      "binaries": {
        "linux/amd64":"https://example.com/gaia.zip?checksum=sha256:aec070645fe53ee3b3763059376134f058cc337247c978add178b6ccdfb0019f"
      }
    }
    ```

    You can include multiple binaries at once to ensure more than one environment will receive the correct binaries:

    ```json
    {
      "binaries": {
        "linux/amd64":"https://example.com/gaia.zip?checksum=sha256:aec070645fe53ee3b3763059376134f058cc337247c978add178b6ccdfb0019f",
        "linux/arm64":"https://example.com/gaia.zip?checksum=sha256:aec070645fe53ee3b3763059376134f058cc337247c978add178b6ccdfb0019f",
        "darwin/amd64":"https://example.com/gaia.zip?checksum=sha256:aec070645fe53ee3b3763059376134f058cc337247c978add178b6ccdfb0019f"
        }
    }
    ```

    When submitting this as a proposal ensure there are no spaces. An example command using `gaiad` could look like:

    ```shell
    > gaiad tx upgrade software-upgrade Vega \
    --title Vega \
    --deposit 100uatom \
    --upgrade-height 7368420 \
    --upgrade-info '{"binaries":{"linux/amd64":"https://github.com/cosmos/gaia/releases/download/v6.0.0-rc1/gaiad-v6.0.0-rc1-linux-amd64","linux/arm64":"https://github.com/cosmos/gaia/releases/download/v6.0.0-rc1/gaiad-v6.0.0-rc1-linux-arm64","darwin/amd64":"https://github.com/cosmos/gaia/releases/download/v6.0.0-rc1/gaiad-v6.0.0-rc1-darwin-amd64"}}' \
    --summary "upgrade to Vega" \
    --gas 400000 \
    --from user \
    --chain-id test \
    --home test/val2 \
    --node tcp://localhost:36657 \
    --yes
    ```

2. Store a link to a file that contains all information in the above format (e.g. if you want to specify lots of binaries, changelog info, etc. without filling up the blockchain). For example:

    ```text
    https://example.com/testnet-1001-info.json?checksum=sha256:deaaa99fda9407c4dbe1d04bd49bab0cc3c1dd76fa392cd55a9425be074af01e
    ```

When `cosmovisor` is triggered to download the new binary, `cosmovisor` will parse the `"binaries"` field, download the new binary with [go-getter](https://github.com/hashicorp/go-getter), and unpack the new binary in the `upgrades/<name>` folder so that it can be run as if it was installed manually.

Note that for this mechanism to provide strong security guarantees, all URLs should include a SHA 256/512 checksum. This ensures that no false binary is run, even if someone hacks the server or hijacks the DNS. `go-getter` will always ensure the downloaded file matches the checksum if it is provided. `go-getter` will also handle unpacking archives into directories (in this case the download link should point to a `zip` file of all data in the `bin` directory).

Two limits to know about:

* If the download URL points to a local directory (no scheme or `file://`), `cosmovisor` copies only the daemon binary (`bin/<daemon>` or `<daemon>`) into `upgrades/<name>`. Other files in that directory, such as shared libraries or hook scripts, are not copied. Use an archive URL, or install the upgrade by hand, if the upgrade needs them.
* `SIGINT`, `SIGTERM`, and `SIGQUIT` cancel the download, but archive extraction is not interrupted: `cosmovisor` stops after the extraction ends. If the process is force-killed meanwhile, a `upgrades/%download-*` directory can remain. A later install attempt removes the staging directories that no other process uses.

To properly create a sha256 checksum on linux, you can use the `sha256sum` utility. For example:

```shell
sha256sum ./testdata/repo/zip_directory/autod.zip
```

The result will look something like the following: `29139e1381b8177aec909fab9a75d11381cab5adf7d3af0c05ff1c9c117743a7`.

You can also use `sha512sum` if you would prefer to use longer hashes, or `md5sum` if you would prefer to use broken hashes. Whichever you choose, make sure to set the hash algorithm properly in the checksum argument to the URL.

#### Empty upgrade directories

For auto-download or `cosmovisor prepare-upgrade`, let `cosmovisor` create `upgrades/<name>`. Neither download method overwrites an existing directory, even if it is empty.

If you already created `upgrades/v2/bin`, use `rmdir` to remove only empty directories:

```shell
UPGRADE_DIR="${DAEMON_HOME:?}/cosmovisor/upgrades/v2"
rmdir "$UPGRADE_DIR/bin" && rmdir "$UPGRADE_DIR"
```

If `bin` does not exist, skip the first `rmdir`. Once `upgrades/v2` is gone, choose the recovery step for your download method:

* Before the upgrade, rerun `cosmovisor prepare-upgrade` while the node's gRPC endpoint is available.
* For auto-download at the upgrade height, restart `cosmovisor` if it exited. If it is still waiting, it retries automatically.

If either directory contains files, leave the directories in place. To install a verified local executable, check `upgrades/v2/bin/$DAEMON_NAME`:

* If the file is absent, run `cosmovisor add-upgrade v2 ./build/simd`.
* If the file is empty or otherwise invalid, first confirm that `cosmovisor/current` does not point to `upgrades/v2`. Save a copy of the invalid file outside the upgrade directory. Then run `cosmovisor add-upgrade v2 ./build/simd --force`. Never use `--force` to replace the active executable before the upgrade height.

### Checking the Height After a Daemon Failure

If the daemon's `start` command exits with an error before `cosmovisor` detects the upgrade, `cosmovisor` checks the height in the CometBFT block store in read-only mode. The exception is a GoLevelDB store that the crash left with two journals: `cosmovisor` recovers it to read the height. This check supports GoLevelDB and PebbleDB. Set `DAEMON_HOME` to the node's home directory.

For `db_backend` and `db_dir`, command-line flags take precedence over daemon environment variables, then `config/config.toml`, then CometBFT defaults. The variable prefix comes from the executable name after resolving symbolic links (for example, `EXRPD_DB_DIR` for `exrpd`). A custom `db_dir` does not move `data/upgrade-info.json`. Back up any database outside `DAEMON_HOME/data` separately.

### Waiting for the Upgrade Binary

By default, `cosmovisor` exits with an error if the upgrade binary is not available when the chain halts for an upgrade. When `DAEMON_UPGRADE_BINARY_RETRY_INTERVAL` is set to a nonzero duration (at least `1s`, e.g. `5s`), `cosmovisor` keeps running and retries at that interval until the binary is available, then runs backup, pre-upgrade hooks, and switches `current`.

At each attempt, `cosmovisor`:

1. Uses `upgrades/<name>/bin/$DAEMON_NAME` if it is a regular, non-empty file.
2. Otherwise, if `DAEMON_ALLOW_DOWNLOAD_BINARIES=true` and `upgrades/<name>` does not exist, fetches the upgrade info and downloads the binary in a single pass into a unique `upgrades/%download-*` directory, moving it atomically to `upgrades/<name>` only after download, checksum verification, and non-empty checks succeed.

While waiting, `cosmovisor` logs a warning on the first failure, whenever the failure reason changes, and at most once per minute while unchanged. HTTP downloads have no total time limit. They time out and retry cleanly only if the server sends no data for 30 seconds, and `SIGINT`/`SIGTERM`/`SIGQUIT` cancels the wait and cleans staging. A download in progress stops at once. An archive extraction in progress finishes first (see [Auto-Download](#auto-download)).

To place a binary manually during a wait, copy to a temporary file on the same filesystem and move it atomically into place (or use `cosmovisor add-upgrade`, which writes atomically):

```shell
UPGRADE_BIN_DIR="$DAEMON_HOME/cosmovisor/upgrades/v2/bin"
mkdir -p "$UPGRADE_BIN_DIR"
cp ./build/simd "$UPGRADE_BIN_DIR/simd.tmp"
mv "$UPGRADE_BIN_DIR/simd.tmp" "$UPGRADE_BIN_DIR/simd"
```

Operational notes:

* Manual binaries placed on disk are used as-is without checksum verification.
* If a download is in progress when you place the binary, `cosmovisor` uses your binary only after the download ends. To use it at once, restart `cosmovisor`.
* If you created `upgrades/<name>` before auto-download, see [Empty upgrade directories](#empty-upgrade-directories).

### Preparing for an Upgrade

Do not create `upgrades/<name>` before running `prepare-upgrade`. Even an [empty upgrade directory](#empty-upgrade-directories) blocks the download.

To prepare for an upgrade, use the `prepare-upgrade` command:

```shell
cosmovisor prepare-upgrade
```

This command performs the following actions:

1. Retrieves upgrade information directly from the blockchain about the next scheduled upgrade.
2. Downloads the new binary specified in the upgrade plan into a unique `upgrades/%download-*` directory.
3. Verifies the binary's checksum (if required by configuration).
4. If `upgrades/<name>` does not exist, moves the verified download into place atomically. Otherwise, compares the downloaded executable with the installed one. This comparison does not cover other files in the archive.

Each `prepare-upgrade` needs access to the download and enough space to stage it. If the executables differ, the command returns an error and leaves the installed file intact. `run` still uses the installed binary. Before the upgrade height, verify the correct release and replace the executable with `cosmovisor add-upgrade <name> <path> --force`.

The `prepare-upgrade` command provides detailed logging throughout the process, including:

* The name and height of the upcoming upgrade
* The URL from which the new binary is being downloaded
* Confirmation of successful download and verification
* The path where the new binary has been placed

Example output:

```bash
INFO Preparing for upgrade name=v1.0.0 height=1000000
INFO no upgrade binary found, beginning to download it url=https://example.com/binary/v1.0.0?checksum=sha256:339911508de5e20b573ce902c500ee670589073485216bee8b045e853f24bce8
INFO downloading binary complete
INFO Upgrade preparation complete name=v1.0.0 height=1000000
```

*Note: The current way of downloading manually and placing the binary at the right place would still work.*
