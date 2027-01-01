# Write an operator file

An operator is one YAML file that tells stackr how to run an engine it does not ship, such as a key value store, and how to give each app a slice and a login on it. Write one when an app needs a service that stackr has no built-in engine for, and the image has its own tools to make databases and users.

For importing a file, see [Operators](operators.md). This page is for the person who writes the file. The file uses contract 1, the only contract this stackr serves.

## A small file

This file parses. The commands under `actions` are placeholders for programs in the image, so it will not run against a real engine as it is.

```yaml
contract: 1
name: tinykv
label: TinyKV
description: A small key value store, one database per slice.
version: "1.4.0"
image: docker.io/example/tinykv:1.4.0
port: 6379
volumes:
  - /data
slices:
  noun: database
  first: 1
  max: 16
actions:
  ready:
    script: |
      tinykv-cli ping
  slice_ensure:
    command:
      - tinykv-op
      - slice-ensure
  slice_drop:
    command:
      - tinykv-op
      - slice-drop
  grant_ensure:
    command:
      - tinykv-op
      - grant-ensure
    secrets: stdin
  grant_drop:
    command:
      - tinykv-op
      - grant-drop
outputs:
  url:
    value: tinykv://{user}:{password}@{host}:{port}/{slot}
  host:
    value: "{host}"
  port:
    value: "{port}"
  database:
    value: "{slot}"
  username:
    value: "{user}"
  password:
    value: "{password}"
```

The shipped file `operators/valkey.yml` in the repo is a complete, working example. It also uses a `start` script and an owner record per slot.

## Fields and limits

The whole file is one YAML document of 64 KB at most. A key stackr does not know is refused. The message is `this key is not known to this version of stackr (line N), remove it`.

| Field | Needed | Limits |
| --- | --- | --- |
| `contract` | yes | `1` |
| `name` | yes | 2 to 32 characters: lower case letters, digits and dashes, starting with a letter. Not the name of a built-in engine such as `postgres` or `s3`. |
| `label` | yes | One line, up to 40 characters. |
| `description` | no | One line, up to 200 characters. |
| `version` | yes | Free text, one line, up to 64 characters. |
| `image` | yes | An image reference with a tag, a digest, or both, such as `docker.io/example/tinykv:1.4.0`. A digest is `@sha256:` followed by 64 lower case hex digits. stackr pins the digest when the file is reviewed. Up to 300 characters. |
| `port` | yes | 1 to 65535. |
| `start` | no | A `script` or a `command`, see [Start](#start). |
| `env` | no | Names: letters, digits and underscores, not starting with a digit, up to 64 characters. Not `PASSWORD`, and no name starting with `STACKR_`. Values: literal text, one line, up to 1000 characters, no `{placeholder}`. |
| `volumes` | yes | At least one. Absolute paths written clean, such as `/data`. Not `/`. Up to 255 characters each, no path twice. |
| `restart` | no | `no`, `on-failure`, `unless-stopped` or `always`. Left out, the container gets `unless-stopped`. |
| `slices` | yes | A block. See [Slots](#slots). |
| `actions` | yes | Five required, `restored` and `observe` optional, see [Actions](#actions). |
| `outputs` | yes | At least one. Names: lower case letters, digits and underscores. Values: one line, up to 1000 characters, see [Outputs](#outputs). |

A `script` or a `command` in `start` or in an action must have exactly one of the two. A script is text with printable characters and line breaks, with no carriage returns, and it may not be empty. A command is a list of words, each one line of up to 1000 characters.

## Actions

Every action has a `script` or a `command`. A script runs as `sh -eu -c <script>`. A command runs as the words you write. Five actions are required: `ready`, `slice_ensure`, `slice_drop`, `grant_ensure` and `grant_drop`. `restored` and `observe` are optional. Use only the actions in the table.

Each action has a `timeout` in whole seconds, from 1 to 60. The default is 5 for `ready` and `observe`, and 30 for the others. When the time runs out, stackr treats the outcome as unknown, see [Exit codes](#exit-codes).

| Action | When it runs | What it must do |
| --- | --- | --- |
| `ready` | After each start of the container, before any login is replayed and before any change to a slice or login. | Exit 0 only when the engine accepts logins. Exit 10 while it is still starting. |
| `slice_ensure` | When a slice is made, or made again. | Make the slice exist, with its slot if it has one. Do nothing if it is already there. |
| `slice_drop` | When a slice is dropped. | Remove the slice's data. Removing something that is already gone is a success. |
| `grant_ensure` | When a login is made, when its access changes, and after each start. | Make the login exist with the password it is given and the access it is given. |
| `grant_drop` | When a login is removed. | Remove the login. Removing a login that is already gone is a success. |
| `restored` | Once, after stackr has written a backup back into the volume, and before any login is replayed. | Whatever the engine needs after its data was replaced. |
| `observe` | When someone opens Stats on the instance. | Change nothing. Print up to 20 lines of `name=number`, with names of lower case letters, digits and underscores, up to 40 characters. Anything else shows `not available`. |

### What each action gets

Every action gets these variables:

- `STACKR_CONTRACT`, always `1`.
- `STACKR_ACTION`, the name of the action.
- `STACKR_INSTANCE_ID`, the id of the instance.

Slice actions also get:

- `STACKR_SLICE_ID`, the id of the slice. It stays the same when a kept slice comes back.
- `STACKR_SLICE`, the slice name. This is also the name of its database or unit.
- `STACKR_SLOT`, the slot number. Only when `slices.max` is set.

Login actions also get:

- `STACKR_GRANT_ID`, the id of the login.
- `STACKR_USER`, the login name.
- `STACKR_ACCESS`, `read` or `write`.
- `STACKR_PREVIOUS_ACCESS`, the access the login had before. Only when the access changes.

The actions also see the container's environment, which holds the file's `env` values.

### The password

Only `grant_ensure` gets the password. Any other action that sets `secrets` is refused. The password arrives in one of two ways, set by `secrets` on `grant_ensure`:

- `env` (the default). The variable `PASSWORD` is in the action's environment.
- `stdin`. stackr writes one line, `PASSWORD=<password>`, then closes the input.

Never put the password on a command line. Every process on the machine can read another process's arguments, so a password in an argument can be read by anyone who runs `ps`. The review of a file warns when a script seems to put `$PASSWORD` into the arguments of another program. The check reads the script's text only. It does not follow variables or functions, so a clean review is not proof.

Do not write the password, or any login, to a file on the volume. Backups copy the volume.

## Exit codes

An action reports its result with its exit code.

| Code | Meaning | What stackr does |
| --- | --- | --- |
| 0 | Done. | Records the row as settled. |
| 10 | Try again later. | Runs the action again after 1, 2, 4, 8 and 15 seconds, six runs in all. If it still says 10, the change stops with `<tile> is not ready for this yet, try again.` The row stays pending. |
| 20 | Refused, with the reason on the first line of stderr. | Shows the first stderr line to the user as the reason. If stderr is empty it shows `<tile> refused this.`. A row made by that call is removed and its slot is freed. An older row stays, with the reason. |
| 126 or 127 | The command could not be run, or was not found. | Counts as failed. |
| 128 and up | The process was killed, for example by running out of memory or a stopped container. | Not known. stackr does not know whether the action ran. See below. |
| any other | Failed. | Shows `<tile>: <action> failed: <first stderr line>`, or `exit code N` when stderr is empty. The row stays pending or deleting with the reason. |

The first stderr line is shown as the reason. It is printed characters only, at most 200 characters, and the password is replaced with `****` if it appears in it. Write the first line of stderr for a person to read.

A timeout, a lost connection, or a broken output stream is also not known. For an unknown outcome, stackr keeps the id of the running action on the instance. Until that run has ended, the next change to the instance stops with `<tile> is still finishing its last action. Wait, or restart it.` After it has ended, stackr runs the same action again. Actions run again with the same ids, login and slot, so write each action so that a second run is safe, see below.

## Every action may run twice

An action can run again after a retry, after a timeout, after the panel restarts, or after an unknown outcome. So each action must reach the same state however many times it runs. The usual way is to check first, then change, and to exit 0 when the state is already right.

Keep an owner record for each slot, so a slot can belong to one slice only. The shipped Valkey file keeps it in database 0, under the key `stackr:owner:<slot>`, with the slice id as the value. In `slice_ensure`, the steps are:

```sh
owner=$(tinykv-op owner-get "$STACKR_SLOT")
if [ "$owner" = "$STACKR_SLICE_ID" ]; then exit 0; fi
if [ -n "$owner" ]; then echo "this slot belongs to another slice" >&2; exit 20; fi
tinykv-op owner-set-if-free "$STACKR_SLOT" "$STACKR_SLICE_ID" || { echo "this slot was just taken" >&2; exit 20; }
```

The first line lets a second run pass. The second line refuses a slot that another slice owns. The third line must set the record only if it is still free. Use the engine's own "set if not exists" command for that step, as Valkey's file does with `SET ... NX`.

`slice_drop` works the same way in reverse: it clears the data, then the owner record. A drop of a slot that is already free exits 0.

## Start

`start` is the container's entrypoint. When it is set, stackr replaces the image's entrypoint with `sh -eu -c <script>` (or with the words of `command`), and the command is empty. When it is left out, the image's own entrypoint and command run. The script runs as the image's user, as the actions do.

Write `start` so that the engine stays in the foreground, for example with `exec` as the last line.

Every start is new:

- The admin password is made inside the container, on every start. stackr does not hold an admin password for an operator's engine, so nothing outside the container may depend on one. The shipped Valkey file writes its config to `/run/stackr`, which is not on the volume, and makes a new password each time.
- After each start, stackr runs `ready`, then `slice_ensure` and `grant_ensure` for every slice and login it has. The logins come back by themselves. The status word of the instance stays `starting` until that is done.

So never keep logins or the admin password on the volume. A new start makes them again.

## Slots

A slice is one database, or one unit, cut from the instance. When `slices.max` is set, each slice gets a slot number, and the slots run from `first` to `first + max - 1`. In the example above, that is 1 to 16.

- `noun` is the word people see, such as `database`. It is required, up to 32 characters.
- `note` is one line of up to 200 characters. It is optional. The panel shows it where a slice is added and in the slice drawer.
- `first` is the first slot number, from 0 to 100000. Default 1. It needs `max`.
- `max` is how many slots there are, from 1 to 100000. Leave it out and the engine has no slot numbers. Then `STACKR_SLOT` is not set, and no output may use `{slot}`. `max: 0` is refused.
- `first + max - 1` must not go past 100000.

Kept data takes a slot. When a slice is removed with `on_remove: keep`, which is the default, its data stays on the instance and its slot stays taken. Add the same slice back, with the same stack, env and name, and it gets the same slot and the same `STACKR_SLICE_ID`. When `on_remove: drop` is set, `slice_drop` runs and the slot is freed. See [Operators](operators.md#kept-data-and-slots).

## Outputs

An output is one value that apps read, such as a URL. Each login gets its own copy of every output.

The placeholders are:

- `{user}`, the login name.
- `{password}`, the login's password.
- `{host}`, the instance's host name, as stackr gives it to apps.
- `{port}`, the port from the file.
- `{slot}`, the slot number. Only when `slices.max` is set.
- `{slice}`, the slice name.

Any other `{name}` is refused, and so is a `{` with no `}`, or a `}` with no `{`. Values are filled in one pass, so a value is never filled in twice.

An output whose value holds `{password}` is secret. The author cannot make it otherwise.

## What stackr refuses on such an instance

An instance of your engine runs only what the file says. stackr refuses these on the instance, at save, at plan and at deploy: `image_ref`, `command`, `entrypoint`, `env`, `files`, `volumes`, `health.exec`, `user`, `devices`, `privileged` and `host_network`. The message is `<tile> runs an imported operator, so it takes no own <field>.`

Memory, CPU and the node stay editable.

## Test a file by hand

You can run the file's steps with plain Docker commands before you import it. This copies what stackr runs, but it is not stackr's own runner. Use test values only.

Start the container with the start script as its entrypoint, so that it runs as `sh -eu -c <script>`:

```bash
docker run -d --name tk-test -v tk-test-data:/data \
  --entrypoint sh docker.io/example/tinykv:1.4.0 -eu -c "$(cat start.sh)"
```

Run `ready` and check its exit code:

```bash
docker exec -e STACKR_CONTRACT=1 -e STACKR_ACTION=ready -e STACKR_INSTANCE_ID=test \
  tk-test sh -eu -c "$(cat ready.sh)"; echo "exit $?"
```

Run a slice action with its variables:

```bash
docker exec -e STACKR_CONTRACT=1 -e STACKR_ACTION=slice_ensure -e STACKR_INSTANCE_ID=test \
  -e STACKR_SLICE_ID=test-slice-1 -e STACKR_SLICE=test_slice_1 -e STACKR_SLOT=1 \
  tk-test sh -eu -c "$(cat slice_ensure.sh)"; echo "exit $?"
```

Run `grant_ensure` with the password on stdin, as `secrets: stdin` does:

```bash
printf 'PASSWORD=%s\n' 'test-password' | docker exec -i \
  -e STACKR_CONTRACT=1 -e STACKR_ACTION=grant_ensure -e STACKR_INSTANCE_ID=test \
  -e STACKR_SLICE_ID=test-slice-1 -e STACKR_SLICE=test_slice_1 -e STACKR_SLOT=1 \
  -e STACKR_GRANT_ID=test-grant-1 -e STACKR_USER=app1 -e STACKR_ACCESS=write \
  tk-test sh -eu -c "$(cat grant_ensure.sh)"; echo "exit $?"
```

Then restart the container with `docker restart tk-test`, run `ready` and `grant_ensure` again, and check that each one still exits 0. Run `slice_ensure` a second time and check that it exits 0 too. Clean up with `docker rm -f tk-test` and `docker volume rm tk-test-data`.
