# How It Works

The agent runs as root on the host. It needs `bootc`, `skopeo` and `systemctl`, and `ostree` on a host without composefs.

## Follow a Tag

- Reads the tag at start, then every `BOOTC_AGENT_CHECK_INTERVAL` (default `15m`).
- Tag on another image than the next boot: `bootc switch` to its digest. Image in the rollback slot already: `bootc rollback`.
- Host on the image already, another one staged: drops the staged one.
- `BOOTC_AGENT_APPLY=true`: reboots at once. Else the image waits for the next reboot.
- Never moves a host to another repository. Boot it from the right one first.
- Failed check, for example registry down: nothing moves. Next try after 30 seconds, or sooner with a shorter check interval.
- Login: the file bootc uses, for example `/etc/ostree/auth.json`.
- With `BOOTC_AGENT_APPLY=true` a `bootc switch` or `bootc rollback` by hand within the same repository is undone. Stop the agent for such work.

## Health Check

- `BOOTC_AGENT_HEALTH_CMD` runs after the boot into a new image. No command: every image counts as healthy.
- May fail for up to `BOOTC_AGENT_HEALTH_TIMEOUT` (default `5m`). Then the host goes back to the image before. No such image on the host: it stays and waits for another one.
- Host goes down during the check: the check runs again after the boot. No result in 3 boots counts as failed.
- A failed image is remembered. It is not tried again until the tag has moved to another image. A reload of the service (`kill -USR1`) gives it no new try.
- That is why this agent exists: bootc's own update timer does not know a failed image and can undo a rollback, see `bootc-rollback(8)`.
- Tag moved back to an image it had before, and that did not fail here: no health check for it. Else two bad images would swap forever.
- An image that does not boot far enough to start the agent needs another tool, for example greenboot.

## Reboot Limit

- 3 own reboots in 30 minutes: the agent waits until the 30 minutes are over, then checks the tag at once.
- 3 for one image without a healthy result: the agent waits until the tag moves.
- Both end early when the tag moves to another image that has not failed here, or after `kill -USR1` to the agent.
- Leaving a failed image is always allowed.

## State

- `/var/lib/bootc-agent/state.json`: what should boot next, the last result, the failed image, the hold.
- Not readable: moved aside as `state.json.unreadable-<time>` if possible. The agent starts fresh and no longer knows the failed image.
- Not writable: a healthy host is not moved.

## Failed and Hung Pulls

- A failed move is tried again after 1, 2, 4 minutes and so on, at most 30 minutes apart. `kill -USR1` tries at once.
- A pull without progress for `BOOTC_AGENT_PULL_STALL_TIMEOUT` (default `5m`, `0` is off) is ended and counts as failed.
- Progress: 64 KiB read or written, a process that starts or ends, CPU work, or a wait for the disk.
- The tag is read again after the pull. Moved away: no reboot into the pulled image.
- Without `BOOTC_AGENT_APPLY=true` only the next check does that. A reboot before it boots the pulled image.

## Many Hosts on One Tag

- `BOOTC_AGENT_MAX_DELAY` (default `0`, off): random wait up to this long before the pull and again before the reboot.
- The tag is read again after each wait, so a bad image can still be stopped.
- A host on a failed image does not wait.
- No guarantee that hosts never reboot together. Use several tags for that.

## Webhook

- Optional. No `BOOTC_AGENT_SECRET`: no listener, no open port.
- With a secret: listens on `:9180`, or on `BOOTC_AGENT_LISTEN`. TLS with `BOOTC_AGENT_TLS_CERT` and `BOOTC_AGENT_TLS_KEY`.
- Request: `POST /webhook`, `Authorization: <secret>`, any JSON that names the repository and the tag.
- Without TLS the secret crosses the network in clear text. Use TLS or a network you trust.
- Means only "check now". The tag in the registry decides what happens.
- A failed image is not tried again because of a webhook.

```bash
curl -H "Authorization: $SECRET" -d '{"repository":"os/base","tag":"stable"}' https://host.example.com:9180/webhook
```

## Requests to the Registry

- A check is a `HEAD` for the tag. If the registry wants a new token: a token request and a second `HEAD`.
- The manifest is read at the start of the agent and when the tag has moved.
- The login goes over https to the token service that the registry names, also on another host or port. The token goes only to the registry. Redirects are not followed.
- With `BOOTC_AGENT_REGISTRY_HTTP=true` the login goes over http, in clear text, and only to the registry itself. Use it only in a network you trust.
- Registry on https, token service on http: no login is sent.
- Any `HEAD` problem: one line in the journal, and the manifest is read with `skopeo` instead.
- Registry without TLS: set `BOOTC_AGENT_REGISTRY_HTTP=true`, and allow it in `registries.conf` for the pull.
