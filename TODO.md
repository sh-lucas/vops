# TODO

Ideas with a design sketch. Done things move to README/reference; decisions to reference/decisions.md.

## Deploy friction (from the `atende` deploy, 2026-12-17)

What cost time in a real deploy was at vops' edges, not in `sync`/`apply`:

- **TLS/ACME status in the cli.** A failed issuance (Cloudflare 525 for ~5 min, LE answering 405/503) only showed in the proxy's journal; `vops events` had nothing. Record issuance attempts/failures as events, show cert state per host in `vops status` and the dashboard, notify on repeated failure.
- **Bind-mounted config files don't redeploy.** The plan hashes build contexts (`treeHash`) but not the content of bind-mounted files in the repo, so changing e.g. an Asterisk config needs a manual `vops restart` (and the config ended up duplicated between the app repo and the infra repo). Hash in-repo bind sources into the service's spec.
- **`vops plan` vs local commits.** After a local commit, `plan` said "nothing to do" (it plans the host's git) and `sync -y` right after created 6 services. Warn when the local HEAD isn't on the host yet, or plan against the local tree.
- **Host vs origin drift.** `env set` commits `.secrets.age` and `sync` pushes to the host, but nothing pushes to origin: the repo sat "ahead 3" while CI deploys from GitHub. Say it in the output (`not pushed to origin`) or in `vops status`.
- **`vops registry login`** for humans: mint a token over ssh and run `podman login` with it, so nobody pastes the admin password anywhere.
- **`vops exec <project> <svc> -- cmd`** for bootstrap and maintenance (creating the CRM admin/API key needed ssh + `podman exec`).
- **Published UDP/TCP ports vs host firewall.** `10000-10099/udp` was published but the host firewall blocked it (fixed with a separate `nixos-rebuild`). The plan should warn when a published port isn't open in the active firewall.

## Proxy

- Basic-auth and/or IP allow/deny in front of a project's routes (`x-vops`), for staging and previews. Bumps `proxy.Version`.
- A listener change or a `proxy.Version` bump re-execs the proxy, so sites blink; hand the listening sockets to the new process to make it seamless.

## Security

- Fuzz the registry manifest parser and the log query parser.

## Releases

- Warn when a push overwrites an existing non-`latest` tag (a service on `myapp:v2.1.8` only redeploys when `v2.1.8` itself is pushed again; document it).
- Prebuilt release binaries (amd64/arm64) so install and CI don't need go.

## Notifications

- Outbound webhooks (generic JSON, ntfy, Discord, Slack) as one more kind of device: a row with its URL (a secret, sealed like env), the same kinds, toggles and access rule, "Send test", added from the Notifications page.
- Maintenance mute for everyone with an end (`vops notifications mute 2h`, a banner while on): hand work on the host (backups, moving a project) today means stopping the daemon and writing `notify_prefs` rows by hand to not wake the team, and putting them back after.

## Data

- Scheduled off-host export of snapshots (ssh, S3-compatible); `vops snapshot export|import` exists.
- Tag built images per commit (keep the last N) so built services can roll back too (today image rollback skips them).
- Delete a preview's `preview-*` registry tags when it's removed (today they stay until `vops registry rm`).
- `vops migrate-db` for the dump/restore/verify dance in reference/migrating.md (postgres, mysql).
- Re-pull third-party tags (`postgres:16`) on demand from the dashboard ("update images").
