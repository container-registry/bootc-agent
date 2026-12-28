# How It Works

The agent runs as root on the host. It needs `bootc`, `skopeo` and `systemctl`.

## Follow a Tag

- Reads the tag at start, then every `BOOTC_AGENT_CHECK_INTERVAL` (default `15m`).
- Tag on another image than the next boot: `bootc switch` to its digest. Image in the rollback slot already: `bootc rollback`.
- Host on the image already, another one staged: drops the staged one.
- `BOOTC_AGENT_APPLY=true`: reboots at once. Else the image waits for the next reboot.
- Never moves a host to another repository. Boot it from the right one first.
- Registry down: nothing moves, next try after 30 seconds.
- Login: the file bootc uses, for example `/etc/ostree/auth.json`.
- With `BOOTC_AGENT_APPLY=true` a `bootc switch` or `bootc rollback` by hand is undone. Stop the agent for such work.
