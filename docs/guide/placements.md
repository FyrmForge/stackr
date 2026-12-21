# Placements

A placement is a name for a place envs run. It stands on one node at a time. Orgs, stacks and envs pin to a placement; only server admins see the node behind it.

## What a member does

List the placements open to your org:

```bash
stkr placements
```

Each row shows the tags, whether it has a public IP, whether it is online and whether you can use it now. A placement with no node yet, or an offline one, is not usable: new work waits.

Pin an org, a stack or an env. New envs go to the pinned placement, else to `default`:

```bash
stkr pin eu-prod --org acme
stkr pin eu-db --stack shop
stkr pin --clear --stack shop
```

### Which pin wins

An env's placement comes from the most specific pin, in this order:

1. The env's own pin.
2. The stack's pin.
3. The pin of the env's tier (see below).
4. The org's pin.
5. `default`.

An env pin is stored even when it equals what the env would inherit anyway, so it stays put when a higher pin changes. Naming a placement when you create an env counts as that env's pin. `stkr pin --clear --stack shop --env prod` makes it inherit again.

A PR env has no pin of its own. It runs wherever its base env runs, even if its slug matches a pinned tier.

### Tier pins

A tier can pin its envs to a placement. Only an org owner sets it:

```bash
stkr tier set prod --pin eu-prod
stkr tier set prod --pin ""
```

The same key goes in the org file: `tiers: prod: {pin: eu-prod}`. Setting or clearing a tier pin moves every env whose placement now changes, with the usual plan. Envs that end up on the same node only get the new placement name, with no job. A new env in a pinned tier starts on the tier's placement.

Renaming a tier onto a slug that envs use, or renaming an env into a pinned tier, shows the same plan or is refused. A placement that only a tier or env pin uses cannot be deleted or unshared.

Before moving occupied environments, Stackr checks the source, destination, storage and release images. Review the affected environments, backup destination, downtime and DNS changes. One approval covers the listed moves. A material change requires a fresh plan.

The CLI prints the plan before asking for confirmation. Use `--yes` to approve it without a prompt.

```bash
stkr pin eu-prod --stack shop --env prod
stkr pin eu-prod --stack shop --yes
```

For an org or stack pin, `stkr pin` waits for every reviewed environment to finish moving. It exits with an error if the batch fails or needs attention. Use `--no-wait` to return after dispatch. For individual progress, run `stkr env move-status --stack shop --env prod`.

The same pins go in `stackr-org.yml` and the stack files as `pin: eu-prod`. A pin to a placement the org cannot use, or one whose node lacks a tag the envs need, is refused, from the CLI, the panel or a file. Volumes and operated tiles a stack file declares count before their first deploy: they need a node tagged `storage`.

Pins, ingress and exits are an org owner's to set. A stack file promote that changes one waits for an owner to promote it; a member's promote and a push's auto promote are refused.

Ingress and exits name placements too:

```bash
stkr ingress set eu-prod --stack shop --env prod
stkr exit set eu-prod default --stack shop --env prod
```

## Tags

An env with volumes or an operated database only fits a placement whose node has the `storage` tag. A placement used as an ingress pick needs `ingress`; as an exit it needs `egress`.

To keep a database off the nodes that run the apps, put it in its own stack, pin that stack to a storage placement and link it across nodes. An env is never split between nodes.

## What an admin does

```bash
stkr admin placement ls
stkr admin placement add eu-prod --node h4
stkr admin placement add eu-db --node h3 --open acme,shop
stkr admin placement open eu-db all
stkr admin placement rm eu-db
```

`default` is reserved: it can be repointed and never deleted. Without `--node` a placement has no node yet, and its envs wait. Giving it a node starts them.

Access is per placement: `--open all`, or the org slugs that may use it. Closing a placement never moves envs already there.

The server file declares nodes and placements:

```yaml
nodes:
  h3: {tags: [egress, storage]}
  h4: {tags: [ingress, egress]}
placements:
  default: {node: ctl}
  eu-prod: {node: h4, open: all}
  eu-db:   {node: h3, open: [acme]}
```

The file never creates a node. A node it names that has not joined shows as "Add this node" with the join line filled in. A joined node the file does not name stays, shown as unmanaged.

## Move a placement

Repointing a placement moves every env on it to the new node.

```bash
stkr admin placement move eu-prod h5
stkr admin placement move eu-prod h5 --yes
```

It prints the checks first: target online, mesh link, tags, disk (volumes plus 10%), memory, CPU architecture and source online. A failing check stops it. With all checks passing it asks, naming the envs and their expected downtime; `--yes` answers with the placement's name. The move runs as a job, one env at a time; the command follows it, or pass `--no-wait`.

If an env fails, the placement keeps its old node and the envs already moved stay on the new one. Fix the cause and run:

```bash
stkr admin placement retry eu-prod
```

Approving an organization or server file authorizes the moves shown in its plan. A saved pin or a finished config job alone does not mean every environment has moved. Follow each environment with `stkr env move-status --stack shop --env prod`. Stackr updates the placement’s node after the reviewed moves finish source cleanup.

If a move pauses, check the environment’s move status before taking recovery action. After a failed batch, submitting the same pin retries eligible unfinished moves. Stackr rechecks placement, permissions and the approved data before resuming.

## Repair a release after a move

If a move reached its destination and replicas of the approved release failed to start, **Move progress** may offer **Review release repair** to a server admin. Inspect both nodes and the release job. The review names the destination, the pinned release and every missing replica. Confirm to start those replicas. Deployment jobs stay paused during verification. Stackr keeps the source copy and backups.

Use `--plan` to read the same review in the CLI.

```bash
stkr env move-recover --stack shop --env prod --plan
stkr env move-recover --stack shop --env prod --review <fingerprint>
```

With `--yes`, supply the fingerprint from `--plan` using `--review`. An interactive command can show the current review and wait for confirmation.

If the review changes before confirmation, open it again. Repair requires evidence that Stackr never attempted to start the listed replicas. Moves without that evidence stay paused for inspection and show why repair is unavailable.

## When a node is gone

A move waits for an offline source: bring it back, or forget it. Forgetting a node writes it off and marks its envs lost (`stkr env lost`). Repointing a placement whose node was forgotten restores its envs from their backups on the new node:

```bash
stkr node forget h3
stkr env restore --placement eu-db --to h5
```

Restore is a command-line action, and never part of a server file.

A volume with no backup stops the restore. To go on with it empty, pass `--start-empty`; in the panel, the move's typed confirm names the volumes. While the node stays forgotten, tile and volume edits on its envs change only the records, so `stkr volume rm` can clear a volume first.
