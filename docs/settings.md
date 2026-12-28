# Settings

Environment variable or flag. The flag wins.

| Variable | Flag | Default | What |
|----------|------|---------|------|
| `BOOTC_AGENT_IMAGE` | `-image` | none, required | Image to follow: registry/repository:tag |
| `BOOTC_AGENT_APPLY` | `-apply` | `false` | Reboot into the new image at once |
| `BOOTC_AGENT_DRY_RUN` | `-dry-run` | `false` | Log bootc changes, run none |
| `BOOTC_AGENT_CHECK_INTERVAL` | `-check-interval` | `15m` | How often to read the tag |
| `BOOTC_AGENT_HEALTH_CMD` | `-health-cmd` | none | Shell command that must pass after an update |
| `BOOTC_AGENT_HEALTH_TIMEOUT` | `-health-timeout` | `5m` | How long that command may keep failing |
| `BOOTC_AGENT_MAX_DELAY` | `-max-delay` | `0`, off | Longest random wait before a pull and before a reboot |
| `BOOTC_AGENT_PULL_STALL_TIMEOUT` | `-pull-stall-timeout` | `5m` | End a pull without progress. `0` is off |
| `BOOTC_AGENT_ENFORCE_SIGPOLICY` | `-enforce-sigpolicy` | `false` | Require a signature policy on switch |
| `BOOTC_AGENT_REGISTRY_HTTP` | `-registry-http` | `false` | Registry has no TLS |
| `BOOTC_AGENT_STATE` | `-state` | `/var/lib/bootc-agent/state.json` | State file |
| `BOOTC_AGENT_SECRET` | none | none | Turns the webhook on. Not set: no open port |
| `BOOTC_AGENT_LISTEN` | `-listen` | `:9180` with a secret | Webhook address |
| `BOOTC_AGENT_TLS_CERT` | `-tls-cert` | none | TLS certificate file for the webhook |
| `BOOTC_AGENT_TLS_KEY` | `-tls-key` | none | TLS key file for the webhook |

Wrong settings or no settings file: exit code 78, reason in the journal. The service is not started again. After any other failure it is, 10 seconds later.
