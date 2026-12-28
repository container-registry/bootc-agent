# bootc-agent

Keeps a bootc machine on the image its registry tag points to. Checks the tag, updates, reboots, and rolls back if the new image fails its health check. No open ports needed.

> Work in progress. No release yet.

## Install

The agent goes into the image of the host. It needs `bootc`, `skopeo` and `systemctl` there.

No release yet, so build the agent image first:

```bash
git clone https://github.com/container-registry/bootc-agent
cd bootc-agent
podman build -t localhost/bootc-agent .
```

Settings, file `bootc-agent.env` next to your Containerfile:

```ini
BOOTC_AGENT_IMAGE=registry.example.com/os/base:stable
BOOTC_AGENT_APPLY=true
BOOTC_AGENT_HEALTH_CMD=systemctl is-active sshd
```

A webhook secret (`BOOTC_AGENT_SECRET`) does not belong in the image. In that case leave out the `COPY` of the settings file and write all settings on the host to `/etc/bootc-agent.env`, `chmod 600`. Without that file the service stops at once and stays down: after writing it, run `systemctl restart bootc-agent`.

Your Containerfile:

```dockerfile
FROM quay.io/centos-bootc/centos-bootc:stream10
COPY --from=localhost/bootc-agent /usr/bin/bootc-agent /usr/bin/
COPY --from=localhost/bootc-agent /usr/lib/systemd/system/bootc-agent.service /usr/lib/systemd/system/
COPY bootc-agent.env /etc/
RUN systemctl enable bootc-agent
```

Build and push it, then boot a host from it:

```bash
podman build -t registry.example.com/os/base:stable .
podman push registry.example.com/os/base:stable
```

A host that runs bootc already: `bootc switch --apply registry.example.com/os/base:stable`.

## Usage

Push a new image to the tag. The host moves to it within 15 minutes and reboots.
Health command fails for 5 minutes: the host goes back to the image before and leaves the bad one alone.

```bash
journalctl -u bootc-agent -f    # what the agent does
bootc status                    # what the host runs
systemctl reload bootc-agent    # end a pause after a failed move, not for an image that failed its health command
```

Without `BOOTC_AGENT_APPLY=true` the new image waits for the next reboot.
All settings: [docs/settings.md](docs/settings.md). How it behaves: [docs/how-it-works.md](docs/how-it-works.md).

A regular check is a `HEAD` request: in a registry that counts pulls, a manifest `GET` by tag counts as one, a `HEAD` does not.

## Development

```bash
task setup    # install the pinned tools and the git hooks
task check    # run the gates CI runs
task --list   # everything else
```

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Repository automation is documented in
[docs/repo-automation.md](docs/repo-automation.md), and the release process in [docs/RELEASES.md](docs/RELEASES.md).

## Security

Report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## License

Apache-2.0. See [LICENSE](LICENSE).
