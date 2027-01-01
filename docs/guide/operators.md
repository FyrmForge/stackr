# Operators

An operator is an engine that comes from a file, not from stackr. The file says how to run the engine and how to give each app a slice and a login on it. You import the file, share it with orgs, and an org makes instances of it the same way it makes a postgres or s3 tile.

The file is written by someone else or by you. For writing one, see [Write an operator file](operator-authors.md). The repo ships one, `operators/valkey.yml`, for Valkey. Its details are at the end of this page.

Only a server admin imports, shares and removes operators. Orgs can only use the ones shared with them.

## Import

Panel first: Admin, Operators, "+ Import". Give the file in one of three ways:

- "File text": paste it.
- "Or upload a file": a `.yaml` or `.yml` file.
- "Or a link to the file": an http or https link to the raw file. A link to a web page is refused with `The link is a web page. Give the link to the raw file.`

Click Review. Nothing is stored yet. The screen says "Read the whole file before you approve it." Then click Import.

CLI: `stkr server operators import <file|link|->`. It prints the whole review, then asks `Import <name> <version>?`. A local file or stdin is read by the CLI. A link is read by the server.

### What to look at in the review

The scripts run inside the engine's container, with the data in its volumes. The start script runs as the image's user, and so do the actions. Read every script and command before you approve. Look at:

- The warnings at the top, in a red banner. A warning says `The action <name> puts the password on a command line, where other programs on the machine can read it.` Do not import a file with that warning until the author has fixed it.
- "Pinned to". stackr resolves the image tag to a digest when you review, and that digest is what runs.
- The start, if the file has one, and every action. Each one shows its timeout and how it gets the password, `env` or `stdin`.
- Environment, volumes and restart policy. These are what every instance of the engine runs with.
- The outputs. The ones marked secret carry a password.
- Slices. The noun apps see, and the first and last slot number.

If the file names an operator that already exists, the review says "Compared with revision N, the one that runs now." and lists what changes. The button becomes Update. See [Update](#update).

Some refusals you may see while reviewing or importing:

- `This is the file <name> already runs.` The same text is already imported.
- `This is not the file that was reviewed. Review it again.` The text changed after the review.
- `The image tag now points at another digest. Review the file again.` The tag moved between the review and the import.
- `The registry refused the request, or the image is private.` stackr reads the registry without a login, so the image must be public.
- `The registry has no such image.`
- `The registry does not hold the digest this file pins.`
- `The registry could not be reached. Try again.`

## Share

Nobody but admins can use an imported operator until you share it.

1. Admin, Operators, open the operator. In the Sharing section, click Edit.
2. Pick every organization, or the organizations you want.
3. Click Save.

CLI:

```bash
stkr server operators share valkey --org acme --org beta
stkr server operators share valkey --all-orgs
stkr server operators share valkey
```

With no `--org` and no `--all-orgs`, the share stops. The CLI asks `Stop sharing operator valkey with any organization?` first.

Stopping a share does not touch running instances. They keep running and can still take new slices. No org can make a new instance of it, and the engine no longer shows in its list of engines.

## Update

Import the new file with Update: Admin, Operators, "+ Import", give the new file and click Review. The name is the same as the operator's, so the review offers Update. The review shows "What changes". Click Update. The screen says `Existing instances stay on their revision. New ones use this one.`

If another admin updated the operator after you reviewed the file, Update is refused. Review the file again.

CLI: `stkr server operators update <file|link|->`. It asks `Update <name> to <version>? Instances keep the revision they run; new ones use this one.`

- An instance keeps the revision it was made with. It keeps that revision's file, image and scripts until it is removed.
- A new instance uses the newest revision.
- A fix in the file reaches only new instances. There is no button to move an instance to a new revision.

To move an instance to a new revision by hand:

1. Make a new instance of the operator. It uses the newest revision.
2. Add its slices and connect the apps again, with the same names where the apps depend on them.
3. Copy the data from the old instance to the new one with the engine's own tools, such as its dump and load commands. stackr does not copy the data for you. A backup restores only onto the volume it came from, so it cannot fill a new instance.
4. Remove the old instance when nothing uses it.

The operator page lists every revision, how many instances run each, and which ones.

## Remove

Admin, Operators, open the operator, Remove, then confirm. CLI: `stkr server operators remove <name>`, which asks `Remove operator <name> and all its revisions?` first.

Removing is refused while any instance runs any revision of it. The message names those instances, for example `valkey is still run by acme:shop:dev:cache. Remove those first.` Remove those instances, and then remove the operator.

## Instances

An org makes an instance from the same place as the built-in engines: New tile, source Operated, pick the engine by its name, Create, then Deploy. The name is the one in the file. Only engines shared with the org are listed.

CLI:

```bash
stkr operated create cache --engine valkey --env dev
stkr deploy cache --env dev
```

An instance holds the revision it was made with. Its image, start, volumes, environment and restart policy come from that file. An org cannot set its own image, command, entrypoint, env, files, volumes, health check, user, devices, privileged mode or host network on it. Memory, CPU and the node stay editable.

### Slices

A slice is one database, or the unit the file calls it, cut from the instance. The noun in the file names it: "database" for Valkey. Each app that uses a slice gets its own login on it.

Make a slice from the instance's env, then deploy it:

```bash
stkr slice add cache-db --from acme:dev:cache --env dev
stkr deploy cache-db --env dev
```

The app reads the slice's outputs in its env, the same way as an operated postgres tile:

```yaml
env:
  CACHE_URL: ${{ tile.cache-db.url }}
```

The output names are the ones in the file. Each login gets its own copy of every output.

#### Read and write access

Each app that uses a slice gets read or write access. Set it in the app's tile drawer, under Slice access, or with the CLI: `stkr tile access <app> --slice cache-db --access read`. `--rm` drops the entry, so the slice's default access applies. The default is set on the slice.

#### The slot limit

When the file sets `slices.max`, an instance holds that many slices at most. Each slice takes one slot. A new slice that would not fit is refused with one of these:

- `<instance> holds 16 slices at most, and this would make 17.`
- `<instance> is full: it has 16 slices. Remove one first.`
- `<instance> is full: it has 16 slices, 2 of them kept data that still holds its place. Remove one first.`

Kept data counts against the limit, because its slot stays taken. See the next section for how to free it.

### Kept data and slots

When a slice is removed, what happens to its data depends on its `on_remove` setting. The default is `keep`.

- `keep`: the logins are removed, the data stays on the instance, and the slot stays taken. The data is kept data.
- `drop`: stackr backs up the instance first, then drops the slice's data and frees its slot.

Set it in the slice's drawer, under On remove, or with `stkr slice on-remove <slice> keep|drop`. The CLI asks first when you set `drop`. Removing a slice with `drop` asks `Drop <slice> and delete its data? stackr backs up <instance> first, which stops it briefly for every app on it.`

If the drop fails, stackr keeps trying while On remove is `drop`. Set it to `keep` to stop that, then remove the slice again: it goes and its data stays.

To free the slot of kept data:

1. Add the same slice back: same stack, same env and same name. It gets the same slot, and its data is back.
2. Set its `on_remove` to `drop`.
3. Remove the slice. stackr backs up the instance, drops the data and frees the slot.

The backup that a `drop` takes goes to the panel's own disk, under its data directory. It is not sent to a backup destination. The instance is stopped while it runs, and started again after.

## Backups

A backup of an imported engine always stops the engine first. Every app on the instance stops for a short time while the backup runs. A backup set to pause or live is refused with `<volume> runs an imported engine, so its backup has to stop it. Choose stop mode.`

A restore is checked against the slices. Restore a backup onto the volume it came from, and only when the slices are the same as in the backup:

- A backup of an imported engine restores only onto the volume it came from. Otherwise: `A backup of an imported engine only restores onto the volume it came from.`
- A slice that was in the backup and is gone, or has moved, refuses the restore: `<slice> was in this backup and is gone or has moved, so its data would land in the wrong place. Nothing was restored.`
- A slice made after the backup refuses it, so the restore would not lose it: `<slice> was made after this backup, so the restore would lose it. Nothing was restored.`

So the backup stackr takes before it drops a slice cannot be restored from the panel yet: the slice is gone, and the restore is refused with `<slice> was in this backup and is gone or has moved, so its data would land in the wrong place. Nothing was restored.`

## Valkey

The file in `operators/valkey.yml` runs Valkey 9.2. One instance holds up to 63 slices, and each slice is one of Valkey's databases.

- Databases 1 to 63 are the slices. Database 0 holds stackr's own records, one per slot. Apps do not get database 0.
- Outputs: `url`, `host`, `port`, `database`, `username` and `password`. `url` is a `redis://` address that has all of them. Some apps need the separate values, so use those.
- Channels ignore databases. Slices on one instance can hear each other's pub/sub channels. An app that must not hear another one needs its own instance.
- Each app gets a write login or a read login. A read login can subscribe to channels but not publish.

### What a login may run

Every login works in its own database only. The server refuses any other one.

A write login may run everything a normal app needs: reads, writes, queues, streams, blocking commands, transactions, Lua scripts, function calls, and publish and subscribe.

A read login may run the read commands, subscribe to channels, and run read-only scripts and functions (`EVAL_RO`, `FCALL_RO`). It cannot write or publish.

Both may run what a client library needs to connect: `HELLO`, `AUTH`, `SELECT`, `PING`, `ECHO`, `QUIT`, `RESET`, `INFO`, `COMMAND`, `ACL WHOAMI`, and `CLIENT SETNAME`, `SETINFO`, `GETNAME`, `ID` and `INFO`.

Blocked for both:

| Commands | Why |
| --- | --- |
| `FLUSHALL`, `SWAPDB`, `MOVE` | They reach other databases. |
| `FLUSHDB` | It empties the whole database at once, and no app we tried needs it. |
| `CONFIG`, `ACL`, `DEBUG`, `MODULE`, `SHUTDOWN`, `FAILOVER`, `CLUSTER`, `LATENCY`, `ROLE`, `LASTSAVE`, `PFDEBUG`, `PFSELFTEST`, and `MEMORY DOCTOR`, `STATS`, `MALLOC-STATS`, `PURGE` | They control the server or look inside it. |
| `SLOWLOG`, `COMMANDLOG`, `HOTKEYS` | They show the keys and values of other apps. |
| `SAVE`, `BGSAVE`, `BGREWRITEAOF` | They write the server's files. |
| `REPLICAOF`, `SLAVEOF`, `SYNC`, `PSYNC`, `REPLCONF`, `MIGRATE` | They copy data to or from other servers. |
| `MONITOR`, `CLIENT LIST`, `CLIENT KILL`, `CLIENT PAUSE` and the other `CLIENT` commands | They see or stop other apps. |
| `FUNCTION` (all of it), and `SCRIPT FLUSH`, `KILL`, `SHOW`, `DEBUG` | Functions and scripts are shared by the whole server. Calling them with `FCALL` and `EVAL` works. |
| `RESTORE` | It loads raw data. |

`COPY` works inside the login's own database.

A login can still see three things about its neighbours: how many keys each database holds and which commands the server runs, through `INFO`, and the names of channels in use, through `PUBSUB CHANNELS`. Apps that must not see that need their own instance.

### What the slices share

Memory has no limit per slice. One app that fills the memory makes writes fail for every app on the instance, or the node runs out. A script that runs longer than 5 seconds makes the other apps get `BUSY` until it ends. Restart the instance to stop it. Give an app that can do either of these its own instance.

Python RQ logs `CLIENT LIST command not supported` when it starts. It works without it.

### Python RQ and restarts

RQ's scheduler stops when it loses its connection for more than a second or so, on any Redis or Valkey. The worker keeps running plain jobs, but delayed and repeated ones wait until RQ starts the scheduler again, by default on a check every 10 minutes. A restart or a backup of the instance can cause this. To run them sooner, restart the app's worker tile.

## Troubleshooting

**The instance stays on "starting".** An instance is running only when its engine answers its `ready` check and its logins are back. Look at the slices and logins of the instance: a row that is pending or deleting shows its reason. Then read the instance's logs. A fix in the file reaches only new instances, so an instance stays on the revision it was made with. Make a new instance from the fixed revision and move the data, see [Update](#update). Once the cause is gone, restart the instance from its tile.

**The instance is full.** The slot limit is reached. See [The slot limit](#the-slot-limit). Remove a slice you do not need, or free the kept data, see [Kept data and slots](#kept-data-and-slots).

**A restore is refused.** Read the message. It names the slice that is the reason. See [Backups](#backups).

**An image cannot be pulled.** Review and import check the image before they store anything. Read the message on the image line. Check the image name and its tag. The image must be public, because stackr reads the registry without a login.
