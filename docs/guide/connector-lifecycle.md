# Write connector lifecycle commands

Stackr supports contract 2 for image-based installs in the panel, API, and CLI. [Developer mode](connector-authors.md) uses manifest contract 1.

Lifecycle commands handle installation, local upgrade, and removal. The active command serves the connector's normal HTTP API. See [Install a connector](connector-installs.md#remove) to review a removal, inspect its progress, and recover after a stopped attempt.

```mermaid
flowchart LR
    Install["Run install steps in order"] --> Ready["Start active command and check health"]
    Ready --> Active["Enable capabilities"]
    Active --> Stop["Stop serving"]
    Stop --> Remove["Run removal steps in order"]
    Remove --> Delete["Remove runtime, install and storage"]
```

The top-level `jobs` list still names capabilities such as `dns`. The `lifecycle` block describes commands the installation runs. Removing one connection account and removing its connector installation are separate actions.

The removal review warns about saved dependencies. Once approved, Stackr disables the installation's accounts and closes their routes before running provider cleanup. Managed DNS zones, records, configuration bindings, and shares stay saved with the original connection identity. Private sites and a tailnet-only panel stay closed to public traffic. Stackr keeps the selected DNS zone even if a broader zone also matches. An existing Git binding stays tied to its saved connection.

After local teardown, Stackr deletes the runtime and installation data and erases saved account credentials. A connection with dependencies remains visible by name. Choose a replacement explicitly. To delete the old identity, clear its managed zones and configuration bindings first.

## Manifest

Put this YAML in the image label `dev.stackr.connector.manifest`, as in the [contract 1 author guide](connector-authors.md#build-the-image). The example uses Python for the finite commands and an existing connector binary for serving. Package both in the same image.

```yaml
contract: 2
name: lifecycle-example
label: Lifecycle example
version: 1.0.0
setup:
  - title: Settings
    fields: []
jobs: [dns]
run:
  port: 8080
  memory_mb: 64
  cpu: 0.25
lifecycle:
  install:
    permissions: [storage]
    steps:
      - id: prepare
        name: Prepare local state
        description: Set the initial version of the state stored by this install.
        command: [/usr/bin/python3, /lifecycle.py, prepare]
        retry_safe: true
        timeout_seconds: 30
  active:
    permissions: [storage, private_listener]
    command: [/connector, serve]
  remove:
    permissions: [storage]
    warnings: [This removes the local state for this installation.]
    steps:
      - id: clear_state
        name: Clear local state
        command: [/usr/bin/python3, /lifecycle.py, clear]
        retry_safe: true
        timeout_seconds: 30
```

- `active` and its `command` are required. Omit `install`, `upgrade` or `remove` when you have no commands for that stage. When you declare a finite stage, give it at least one step.
- Each step needs an `id`, a `name` and a `command`. Start an ID with a lower-case letter and use up to 31 more lower-case letters, digits, dashes or underscores. IDs must be unique within the stage. Keep an ID stable when it continues to describe the same work.
- `name` is up to 60 characters. `description` and each entry in `warnings` are optional and up to 300 characters. You can put warnings on a finite stage or on an individual step. The manifest stores these warnings for review. The public review screens do not display them yet.
- A command is a YAML list of strings with the executable first. Quote arguments YAML would otherwise read as numbers, booleans or null. stackr invokes the command directly, with no shell expansion. Avoid passing credentials through arguments or declaring them in the manifest.
- The finite command timeout defaults to 60 seconds. `timeout_seconds` accepts integers from 1 to 600. `retry_safe` defaults to false. Set it to true only when rerunning the command is safe even if its first attempt already changed state.

## Permissions and runtime

| Stage permission | Effect |
| --- | --- |
| `storage` | Lets the stage use this installation's storage API over its isolated bridge. A finite command with neither storage nor public internet has no network. |
| `private_listener` | Allows stackr to call the connector's normal HTTP endpoints. Declare it only in `active`. stackr can check `GET /healthz` during activation without it. |
| `public_internet` | Allows access to public IPv4 destinations without a hostname allowlist. Local networks, private ranges and other stackr services remain blocked. Each stage needs its own approval. |
| `account_settings` | Gives a removal command temporary read access to the saved settings for accounts belonging to this installation. Available only in `remove` and requires its own approval. |

For example, `permissions: [storage, public_internet]` on `remove` asks for this installation's storage and unrestricted public internet destinations during removal. The review shows the broad grant as `lifecycle.remove.public_internet`. Approval for `active` has no effect on removal. Contract 2 refuses the draft `egress` permission and contract 1 host lists. Request and review the broad permission explicitly.

Top-level `permissions` still describe ordinary active API calls such as `addresses.read`. A finite command can access its installation's storage when its stage grants `storage` and can read the removal accounts endpoint when its removal stage grants `account_settings`. The finite command's token expires when its attempt ends.

Every attempt uses the reviewed image digest and its pinned manifest. A later tag push cannot change the commands of a run in progress. Each finite command has its own container, a read-only root and a writable `/tmp`. The container has no host mounts or published ports. Use connector storage for data that must survive another attempt or a restart.

| Environment variable | Value |
| --- | --- |
| `STACKR_LIFECYCLE_STAGE` | `install`, `active`, `upgrade` or `remove`, depending on the command. |
| `STACKR_LIFECYCLE_STEP` | The current step ID for a finite command. |
| `STACKR_LIFECYCLE_SOURCE_VERSION`, `STACKR_LIFECYCLE_TARGET_VERSION` | The reviewed source and target manifest versions for a finite upgrade command. |
| `STACKR_URL`, `STACKR_TOKEN` | The connector API address and its bearer credential. A finite command receives them when its stage has `storage` or `account_settings`. |
| `PORT` | The port for the active HTTP server. |

The active service still speaks the [contract 1 HTTP protocol](connector-authors.md#the-questions-stackr-asks-you). Serve `GET /healthz` on `PORT`, return 200 and `{"contract":1}` once ready, and implement the HTTP calls for your declared capabilities. Keep ordinary provider work in the active service. A stage approved for public internet uses public IPv4 DNS resolvers and cannot use a LAN resolver or private provider endpoint.

### Removal account settings

Declare `account_settings` in `lifecycle.remove.permissions` if your cleanup needs saved provider credentials. On a removal attempt, send `GET /v1/removal/accounts` to `STACKR_URL` with `Authorization: Bearer <STACKR_TOKEN>`. This is a read-only call. The active service and a token granted only storage cannot call it.

The response contains an `accounts` array ordered by connection ID. Each connected account appears with its `id` and its saved `settings` object. Pending setup state stays private to stackr. A partial installation with no connected accounts returns an empty array. When `next_after` is present, pass it as the `after` query parameter to read the next page. Use the account ID and provider state to verify ownership before cleanup.

All removal attempts for the same operation use the same frozen accounts. Each attempt receives its own token, which expires when the attempt ends. Keep settings in memory and out of logs, arguments, and step results. Stackr keeps the saved credentials while cleanup is incomplete and erases them after successful local teardown, including confirmed force removal. Provider credentials are still governed by the provider. A force removal can leave provider cleanup unfinished.

### Example finite commands

The manifest above calls this file at `/lifecycle.py`. Rewriting the same initial value and deleting an already absent key are safe to repeat. The token comes from the environment and is only sent in the HTTP request.

```python
import os
import sys
from urllib.request import Request, urlopen


def storage(method, body=None):
    request = Request(
        os.environ["STACKR_URL"] + "/v1/storage?key=state-version",
        data=body,
        headers={"Authorization": "Bearer " + os.environ["STACKR_TOKEN"]},
        method=method,
    )
    with urlopen(request, timeout=5) as response:
        if response.status != 200:
            raise RuntimeError("Could not update connector storage")


def main():
    if len(sys.argv) != 2:
        return 1
    try:
        if sys.argv[1] == "prepare":
            storage("PUT", b"1")
        elif sys.argv[1] == "clear":
            storage("DELETE")
        else:
            return 1
    except (KeyError, OSError, RuntimeError):
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
```

## Results and recovery

| Command result | What stackr records |
| --- | --- |
| Exit `0` | Succeeded. |
| Exit `3` | Skipped because the step did not apply. |
| Other normal nonzero exit below `128` | Failed with the exit code. |
| Timeout, interrupted command or unconfirmed result | Outcome unknown. |

Use exit `3` only when the step did not apply. Return failure for a denied permission or a failed provider request. stackr records the status and a short runtime message. It leaves command output out of the durable result. Keep credentials out of logs as well as arguments.

```mermaid
flowchart TD
    Start["Record attempt"] --> Run["Run the pinned command"]
    Run -->|Exit 0 or 3| Next["Record result and advance"]
    Run -->|Failure or unknown| Pause["Keep install paused"]
    Pause -->|Safe retry requested| Start
    Pause -->|Unsafe to repeat| Review["Reconcile the outcome before advancing"]
```

If a command fails or has an unknown outcome, inspect that attempt and any provider state it could have changed. For example, a timed-out removal may already have deleted the remote resource. A retry-safe delete should check ownership when the resource exists and succeed when the same resource is already absent. The backend can retry a declared retry-safe step when an operator requests it. It can also retry a job cancelled before the command ran. Earlier completed steps stay complete.

An interrupted run keeps the installation and its storage so the outcome can be checked. Unsafe steps stay paused. In the panel or CLI, an authorized operator can record a verified result or confirm force removal after reviewing what remains. While removal is incomplete, normal capabilities stay disabled. Force removal still requires confirmed local shutdown. The operator takes responsibility for unfinished provider cleanup.

## Upgrade declarations

The optional `upgrade` stage has the same ordered step fields. Stackr accepts local migration commands. An upgrade declaration that requests `public_internet` in the migration stage also needs `reversible: true` or `reversible: false` for review, but the backend refuses to run those migration commands until it supports recovery of external effects.

The upgrade keeps the prior image and settings, snapshots local state, and checks readiness before committing the new version. The new active command can request its own public internet grant. If that command reaches public services and readiness cannot be confirmed, the upgrade stays paused for review. A declaration alone provides no proof that provider state was restored.
