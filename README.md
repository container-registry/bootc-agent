# bootc-agent

Keeps a bootc machine on the image its registry tag points to. Checks the tag, updates, reboots, and rolls back if the new image fails its health check. No open ports needed.

> Work in progress. No release yet. The binary only prints its version so far.

## Install

No release yet. Build it yourself.

Needs Go and [Task](https://taskfile.dev).

```bash
git clone https://github.com/container-registry/bootc-agent
cd bootc-agent
task build
```

Binary: `bin/bootc-agent`.

## Usage

```bash
./bin/bootc-agent -version
```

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
