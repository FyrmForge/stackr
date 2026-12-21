# Backups

Two things are backed up: the panel itself, and the data volumes of your apps.

## Destinations

With no destination, archives stay on the controller under its data dir (`/var/lib/stackr/backups`). That is the same box. Add an S3 destination to get them off it.

1. Admin, Backups, add a destination. It takes an endpoint, region, bucket and keys. Saving writes and deletes a test object, so a wrong endpoint or key is refused at once.
2. Or from the CLI, which prompts for the keys:

   ```bash
   stkr dest add offsite --server --shared --endpoint https://s3.example.com --region eu --bucket stackr-backups
   ```

An org's destination on a private address (a LAN bucket) is saved but waits. Backups to it fail with "Waiting for the server admin to approve LAN access." until an admin approves its host and port under Admin, Host access (or `stkr admin dest-grant-approve <dest>`). Changing the endpoint asks again. An admin can revoke it there too (or `stkr admin dest-grant-revoke <dest>`). A destination a server admin saves is approved on the spot, and so is a tile a server admin deploys.

## The panel

The panel archives its database, master key and proxy certificates on a schedule. The default is daily at 03:00, keeping 14.

1. Admin, Backups, Stackr's own database. Set the schedule, how many to keep and the destination.
2. To run one now, pick its destination next to Back up now (the scheduled one is the default), or:

   ```bash
   stkr admin panel-backup --dest offsite
   stkr admin panel-backups
   ```

3. A copy is also taken before every upgrade.

The pre-upgrade copy stays on the controller, so copy one off the box yourself before you wipe it. The history and `panel-backups` name where each run went.

The archive is encrypted to the recovery key. The installer shows it once, and the box keeps only its public half, so keep the key off the box. If a panel boots without one, it makes one and Admin, Backups shows it once behind your password, with an "I've saved it" button. The warning stays until you confirm.

To change the key, use Rotate the key in Admin, Backups. It asks for your password and shows the new key once. Older archives still need the key they were made with. The archive's name says which: `...-panel-g2.tar.gz.age` needs generation 2.

### What the archive holds

The database, the master key, the cluster and controller keys and the proxy certificates. It leaves out on purpose:

- `install.json`: a restore starts from an install on the new box, with that box's own answers (addresses, bridge subnet).
- Registry images: a tile that builds from its repo is built again when the restored panel redeploys it. An image you pushed to the registry yourself has to be pushed again.
- Job logs, metrics and logs: history, not state. They start empty.
- Local backups: they are volume data on the old disk. Use an S3 destination for anything that has to outlive the box.

The recovery key is never in the archive; keep it off the box.

### Restore the panel

1. Note the old install's flags before the old box is gone (`--panel-host`, `--domain`, `--proxy` and the rest). They are kept in `install.json` in the old box's data dir, which the archive does not hold, so copy that file or write them down. On the new box, install first with the same flags (see [Install](install.md)). Restore needs that install's answers.

   On the same box, the installer copes with what the old install left: `stackr-registry` may still be running, and empty `stackr-builder-net` and `stackr-ingress-*` networks are removed with a printed line instead of failing the address check. A network with a container in it is left and still fails the check.
2. On the controller, as root, from a local archive (they are under `/var/lib/stackr/backups/stackr/_panel/`):

   ```bash
   read -rs STACKR_RECOVERY_KEY && export STACKR_RECOVERY_KEY
   stackr-install restore panel.tar.gz.age
   ```

3. Or straight from S3. A key ending in `/` takes the newest archive under it. Name the old install's id (it is in the old box's `install.json`), or stop at `_panel/`: restore takes the only install there, or lists the ids to choose from:

   ```bash
   export STACKR_BACKUP_ENDPOINT=https://s3.example.com STACKR_BACKUP_REGION=eu
   read -rs STACKR_BACKUP_ACCESS_KEY && export STACKR_BACKUP_ACCESS_KEY
   read -rs STACKR_BACKUP_SECRET_KEY && export STACKR_BACKUP_SECRET_KEY
   stackr-install restore s3://stackr-backups/stackr/_panel/<old install id>/
   ```

The recovery key can also come on stdin with `--key-stdin`, or at the prompt in a terminal. There is no flag for it, other users on the box would see it in `ps`. If the key does not open the archive, restore says which key generation the archive needs.

After a restore the key you restored with stays the box's recovery key, so it opens every new backup too. The key the fresh install printed is dropped. A box that rotated its key after the archive was made keeps its newer one, and restore says so. Restore also brings back the old install's id, so new backups land under the same `_panel/<install id>/` prefix and old scheduled ones keep being pruned. It removes a leftover `master.key.next`.

A restore is refused while the panel database is on a healthy node disk: move it back to the system disk first (`stkr node disk move-panel <node> --back`). If the disk is gone or failing, give it up and restore onto the system disk in one step:

```bash
stackr-install restore --abandon-disk <archive>
```

It first checks and stages the archive, then stops and disables the database's bind unit (the disk's own mount unit file stays), lifts the immutable flag on the empty `db/` folder, writes the layout back to the unmoved one, and runs the normal restore. It refuses when the disk is mounted and answers a write: that disk is healthy, so move back instead. If it stops half way, `move.journal` says `abandoning`, the panel and the installer refuse to start, and running the same command again finishes it. The old database is kept in `swap/` under the data dir as `stackr.db.before-restore-<time>`, with its `-wal` file beside it. Workers reconnect by themselves and keep their tiles running.

On its first boot the restored panel deploys again every tile on the controller that ran before and has no container now. Before those deploys it restores each of their env's empty volumes, operated databases too, from the newest finished backup. The restore jobs run first and the deploys wait for them, so no app starts on an empty volume. Tiles you had stopped stay stopped.

The newest backup has to be reachable from the new box. A backup on an S3 destination is, since the destination's keys come back with the database. A backup on the old controller's local disk went with it. A volume with no backup starts empty, and its deploy log and the security log say `no backup for <volume>; it starts empty`. Anything written after the newest backup is lost. A volume that still holds data is left alone.

The CLI on the controller is logged in as the admin again: restore makes a new API key and writes `/var/lib/stackr/cli.json`, on the admin's first org (the oldest one they are a member of, else the oldest org). The admin's older `installer` and `restore` keys are revoked, and the security log records each one.

The pre-update and pre-move archives are taken before the panel restarts. While the database is on a node disk, backups still go where you set them: put one destination off that disk, since the disk then holds the live database. The old copy a move leaves in `swap/` (`stackr.db.moved-<time>`) is not a backup and is not pruned; Remove old copy deletes it.

## Volumes

A new volume has no backup schedule. The volume shows No backup until you set one: in the volume's Backups tab, or with `backup` on the volume in the stack file. A volume with no schedule is not a problem and raises no warning.

Back up one volume now, list its runs, and restore one:

```bash
stkr backup run <volume-id>
stkr backup runs <volume-id>
stkr backup restore <volume-id> --run <run-id>
```

`stkr backup ls <volume-id>` lists its schedules.

Before removing an orphaned volume or overwriting a volume during restore, Stackr reads back the safety copy from storage and checks its contents and archive structure. If verification fails, the original stays in place and the job reports the failure. This checks archive integrity. Test application recovery separately.

### Temporary backups from environment moves

Stackr keeps the verified temporary backups used by a successful environment move for seven days after it verifies the destination and finishes cleaning up the source. The same deadline applies after environment deletion. A cleanup check runs every 15 minutes and deletes eligible backups. Previously completed moves follow their recorded retention decisions. Failed or uncertain move backups and archives still needed for move recovery remain protected. Scheduled and manual volume backups follow their own retention settings.

Server administrators can see recorded backup attempts, completed uploads and deletion history in the environment's move status. The same history is available with `stkr env move-status [move-id]` and the backup-move status API. Check the destination before relying on a recorded upload.

### When a backup fails

A failing schedule, or the panel backup, opens a problem in the admin banner. The panel retries it by itself 15 minutes after the failure, then 1 hour later, then every 4 hours, until the schedule's own next firing would come first. Then the next firing is the next try. A firing always starts the chain again. Before every backup to an S3 destination, volume or panel, the panel writes a small test object there (a minute at most). If that fails, nothing is paused or dumped, the run fails with the cause, and the retries start. A host that dies in the middle of an upload is not covered. A skipped run (node offline) keeps the pending retry, and a retry that finds the node offline moves to its next try. A firing that never ran is picked up two minutes after its time while a problem of that schedule is open; without one, at the next panel start or daily check. Backups of one volume run one after the other. A running backup is never cancelled by the next firing or an identical press, which wait behind it; only a waiting one of the same schedule, or the same manual press, is replaced. A run cut off by the 12 hour limit or a panel restart is a failure like any other, and one a hard kill left half done is reported at the next start. A backup that is saved but leaves an app paused opens a problem that says so, with no retry, since the archive is good; the next good run clears it. A disabled panel backup schedule is not retried.

Problems with the same cause merge into one line, for example `34 backups failing: cannot reach s3.example.com.` The cause is read from the kind of failure (cannot reach the host, bad certificate, credentials refused, missing bucket, an org destination on a private address that waits for admin approval, or the S3 error code), never from the message. A failure with no known cause stays on its own line. A dismissed "no good backup" problem stays hidden for one more interval of the volume's schedule (the shortest, if it has several), then shows again if there is still no good run. A dismissed failing schedule hides it the same way.

- Retry queues the failed backups again at once. A volume that already has a backup queued or running is not queued twice, and the button is gone while a try is queued or running.
- Dismiss hides the line. Retries go on. It comes back when a run the schedule itself started fails again, when its severity rises, or after the problem cleared and opened again. A failed retry or a failed manual run does not bring it back.
- A good manual backup clears a schedule's problem when it went to the same destination by the same method. A copy on the local disk does not clear a problem of an S3 schedule, and a dump does not clear one of a base backup. A manual panel backup counts for the panel problem only when it went to the destination that failed. Any good backup of the volume clears its no-recent-backup warning.

## Point-in-time recovery

A postgres instance can keep its write-ahead log (WAL) and a weekly base backup, so the archive covers every moment of the last N days, not only the nightly dump. It is on (7 days) for a new instance when the org can use a destination that is not this server's disk, the rule that picks a schedule's destination; otherwise it is off and opt-in. With only the local disk the archive shares the box with the data: it covers a bad migration, not a lost server.

Postgres writes each finished WAL segment (at least one a minute while the database is busy) to a second volume, `<instance>-wal`. The panel ships what is there every minute, encrypted with the destination's key, to the destination of the instance's weekly base backup, and then deletes it from the box.

```bash
stkr operated pitr set pg --days 7     # on; restarts the database once
stkr operated pitr set pg --days off   # off; archived objects stay on the destination
stkr operated pitr status pg           # restorable range, last base backup, archive size
```

In the panel, the instance's Backups tab shows the same and has the switch. Turning it on adds a weekly `base` schedule (edit its time like any schedule) and takes the first base backup as soon as the instance is up. Base backups and WAL sit under `stackr/<org>/<data volume id>/pitr/` on the destination. After each good base backup, bases older than the window are removed, keeping the newest one outside it, with the WAL only they needed. You cannot restore to before PITR was turned on.

In a stack file the window is `pitr_days` on the operated tile (`0` is off; leave it out and the file does not touch it), and `stkr stack export` writes it. Changing it restarts the instance once.

### Restore to a time

A time is RFC3339 with an offset (`2026-11-07T10:42:00+01:00`, or `Z`) or `latest`. It must fall between the oldest restorable moment and the last shipped WAL; the error names both. Restoring takes the newest base backup finished before the time and replays the shipped WAL up to it, so it needs free disk on the instance's node of 1.2 times the base and the WAL it reads, and refuses with the numbers when there is less.

```bash
stkr operated restore pg --at 2026-11-07T10:42:00Z   # a new instance pg-restored-20261107-1042; pg is not touched
stkr operated accept-restore pg-restored-20261107-1042
stkr slice branch shop-db --at 2026-11-07T10:42:00Z   # one slice as it was then
```

`operated restore` makes a real instance tile next to the source (same env and image, its own volume, no slices, no bindings, no backups, no archive) and keeps it: look at it with `logs`, `exec` and `forward`, delete it when done. In the panel it is the **Restore to a time** form on the Backups tab. It needs write access on the source's stack.

`operated accept-restore` puts the copy's data under the source: the source stops, its data volume now holds the copy and restarts with the same address and passwords, every slice and binding is applied again (what existed at the restored time is untouched, what was made after it comes back empty with its current login), the copy's tile goes, the archive state is reset and a base backup is queued. The old data stays as an orphaned volume until orphan retention ends, so a promote can be undone by restoring from it. A slice database dropped after the restored time reappears in the instance with no slice tile for it. The Promote button is on the copy's Backups tab.

`slice branch --at` restores the whole instance to the time in a scratch copy, copies the one slice's database out of it into the new branch, and deletes the scratch copy and its volume, all in one job. A time within two minutes of now is refused: branch without `--at`. Retention never prunes an archive while a restore reads it.

Archiving refuses to start into a destination path that already holds objects the panel has no backup of, so a copy of an instance never writes into the history of the one it came from. The Problems banner shows `pitr.lag` and `pitr.disk` (see [Alerts](alerts.md)).

## Back up a node

This backs up every volume on a worker, one env at a time, as one group.

1. Admin, Nodes, open the node, **Back up node**. Or:

   ```bash
   stkr node backup vps-fsn1
   ```

2. Each env's apps stop while their volumes are copied, then start again. Plan for that downtime.
3. List the results:

   ```bash
   stkr node backups vps-fsn1
   ```

   It shows each group, its status, its destination and every volume's result.

Set a destination first. With none, the archives stay on the controller.
