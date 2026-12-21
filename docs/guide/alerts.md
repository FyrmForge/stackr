# Alerts

stackr posts to one webhook when something needs you:

| Event | When |
|---|---|
| `node.offline` | A worker misses its health checks for about a minute. |
| `node.online` | That worker answers again. |
| `backup.failed` | A backup schedule starts failing. It fires again every 24 hours while it keeps failing, and resets on the next success. A backup skipped because its node is offline is not a failure. |
| `cert.expiring` | A node certificate, the controller certificate or the cluster root has under 14 days left, then again under 3. |
| `disk.low` | A node's Docker disk drops under 10% or 1 GB free. |
| `observe.disk` | Metrics history is on and the controller's free disk drops, less what the logs may still grow to (`observe_logs_max_size`), under twice `observe_min_free`. History stops being written at that floor. |
| `pitr.lag` | A postgres instance's WAL archive has not caught up for 10 minutes (warning), or for an hour, or `archive_command` is failing, or archiving was refused because the destination already holds another instance's archive (critical). Fires once, clears when the archive catches up. |
| `pitr.disk` | The WAL waiting on an instance's archive volume passes 1 GB, or its node's free disk drops under `observe_min_free` (critical). A full disk stops Postgres. |
| `clock.skew` | A worker's clock is more than 30 seconds off the controller's. Nothing is refused; check time sync on the node. |
| `config.invalid` | A bound config file (server or org) does not fetch or parse. Once, until it parses again. See [Config files](config-files.md). |
| `cert.failing` | A host an ingress node serves over HTTPS has no certificate, one for another name, or one that expired or expires within 14 days. Checked daily, Let's Encrypt hosts included. A host added in the last 3 hours is given time. |
| `cert.ok` | That host has a good certificate again. |
| `memory.low` | A node's available memory stays under 10% of its total for 5 minutes (warning). Also fires, as critical, when something is killed for running out of memory (OOM): once when a node's kill line opens, not once per kill, and once per kill of an app that Docker reports. The node's own kill counter also counts kills by the machine's limit and of containers that are not apps. It needs a worker of this version and cgroup v2. The line in the panel counts the kills and clears 24 hours after the last one. It shows with no webhook set. These have no recovery event. |
| `memory.ok` | That node has memory to spare again. |
| `container.crashloop` | An app container restarted 3 times within 10 minutes (critical). Checked once a minute. |
| `container.recovered` | That app stopped restarting. |
| `test` | You press Send test. |

Each event fires once per crossing. It fires again only after the condition clears and comes back, except the daily `backup.failed` reminder. A panel restart does not send again.

A failing backup also shows in the admin banner, with retries after 15 minutes, 1 hour, then every 4 hours until the next firing, merged with other backups that fail for the same reason, and a Dismiss that only hides it (see [Backups](backups.md)). Dismissing is recorded in the security log as `problem.dismiss`.

A message is at most 300 characters. A longer one loses its middle, so the end of an error stays.

## Address problems

These sit in the panel's problem list, with no webhook event of their own.

| Problem | Meaning |
|---|---|
| Address changed from X to Y | Info. A node's public address changed and the records moved. It goes after 24 hours or when you dismiss it. |
| The address changed and its records did not all move | Critical. A zone failed. The next sync tries again. |
| The address changed and waits for you | A single source found the new address, or it did not answer from outside, or it is the first move away from a typed address. Records wait for Move now. |
| Cannot check the public address | The outside lookup has said nothing for an hour and it is the only source. |
| The public address is X and Y depending on who is asked | The tunnel and the outside lookup disagree. Nothing moves until they agree. |
| A node's typed address is X, but the internet sees Y | Critical. Admins get an email. Keep the typed address if it is a load balancer or a relay. |
| A node's address is typed in | Info. Switch it to Automatic, or keep the typed address. Never raised for a node that is Off or not watched. |
| A node was found at X, but nothing answers there | Warning. The router forwards nowhere, or your provider shares the address (CGNAT). |

See [Domains and DNS](domains.md).

## Heartbeat

The webhook only speaks when something is wrong, so a dead panel is silent. A heartbeat is the other half: the panel sends a GET to a URL once a minute, and a dead-man's-switch service (Healthchecks, Uptime Kuma push monitors and similar) alerts you from its side when the pings stop.

Admin, Alerts, Heartbeat. Paste the ping URL and save. A blank URL keeps the stored one; Clear turns it off. Like the webhook URL it shows masked, since it usually holds a token. A failed ping is only logged, never sent as an alert.

## Set it up

1. Admin, Alerts. Paste the webhook URL and save.
2. Optional: set a signing secret.
3. Press Send test. The tab shows the last delivery and why it failed.

From the CLI:

```bash
printf '%s' "$SECRET" | stkr admin alerts set --url https://hooks.example.com/stackr --secret-stdin
stkr admin alerts test
stkr admin alerts show
stkr admin alerts clear
```

A webhook URL often carries a token in its path. The panel shows it as `https://host/…` everywhere: the Alerts tab, `alerts show` and `GET /admin/settings/alert_webhook_url`.

In `stackr-server.yml` the URL is a server param ref, never the URL itself:

```yaml
settings:
  alert_webhook_url: ${{ server.params.alerts.webhook_url }}
params:
  alerts:
    webhook_url:
      type: secret
```

The export writes it that way and stores the live URL in that param. On a new panel, set the param before you apply. The signing secret does not go in the file.

## The body

```json
{
  "event": "node.offline",
  "severity": "critical",
  "node": "worker-1",
  "subject": "worker-1",
  "message": "worker-1 is offline.",
  "at": "2026-10-18T09:00:00Z",
  "panel_url": "https://panel.example.com"
}
```

Severity is `info`, `warning` or `critical`.

With a secret set, each post carries `X-Stackr-Signature: sha256=<hex>`. That is the HMAC-SHA256 of the raw body, keyed with the secret. Check it before you trust the body.

A post times out after 10 seconds. A network error, a 5xx or a 429 is retried up to three more times. Any other answer is final.
