# Credential Tiers

Credential Tiers is a native [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that manages Codex and Antigravity credentials through four clear tiers: Primary, Regular, Backup, and Paused.

The embedded Management Center page uses named policies instead of numeric scores and provides quota refresh, filtering, previews, manual overrides, and an audit history. It reuses the Management Center's saved sign-in state and never asks for or persists a second copy of the management key.

## Features

- Four policies: quota bands, balanced rotation, reset-soon first, and manual primary/backup.
- Quota bands map `>=50%` to Primary, `20–49%` to Regular, `1–19%` to Backup, and `0%` to Paused.
- A failed quota probe keeps the last known result until the configured consecutive-failure threshold is reached.
- Paused credentials use CPA priority `-1` rather than writing `disabled=true`, so a later quota reset can restore them automatically.
- Credential updates preserve the complete auth document and change only CPA priority.
- Nested backup files are excluded from scheduling and writeback.
- Credentials within the same tier remain available to CPA's normal round-robin selection.

## Installation

Install **Credential Tiers** from CLIProxyAPI's Plugin Store, or download the archive for your platform from the [latest release](https://github.com/William-zgx/cpa-plugin-credential-tier-router/releases/latest).

Release archives use this format:

```text
credential-tier-router_<version>_<goos>_<goarch>.zip
```

Extract the dynamic library at the archive root into CPA's matching plugin directory, for example:

```text
plugins/linux/amd64/credential-tier-router.so
```

Enable the plugin in `config.yaml`:

```yaml
plugins:
  enabled: true
  configs:
    credential-tier-router:
      enabled: true
      auto_apply: false
      strategy: quota_bands
      interval_minutes: 15
      provider_scope: codex|antigravity
      antigravity_group: gemini
      failure_threshold: 3
```

Start with `auto_apply: false`, open **Credential Tiers** in Management Center, refresh quota, and review the preview before enabling automatic writeback.

**Preview changes** and **Refresh quota** save the current settings, restart the scheduler, then send `POST /preview`. Preview refreshes and persists the quota cache without writing credential priorities or recording an apply. Saving with auto-apply enabled can still schedule a later write.

For Management Center v1.29.2, use Credential Tiers v0.1.3 and open the plugin from the Management Center served on the same origin (scheme, host, and port). Sign in with **Remember password** enabled on that origin. The embedded page reads both the older `enc::v1::` and newer `enc::v2::` saved sign-in formats.

## Policies

| Policy | Behavior |
| --- | --- |
| Quota bands | Assign tiers from remaining quota. |
| Balanced rotation | Keep healthy credentials in one tier and let CPA rotate them. |
| Reset-soon first | Prefer credentials that reset within 24 hours and still have quota. |
| Manual primary/backup | Apply a fixed named tier to each credential. |

The plugin currently manages `codex` and `antigravity` auth files. For Antigravity, the UI can evaluate either the Gemini quota group or the Claude/GPT quota group.

### Separate Codex quota windows

Under **Quota bands**, turn on **Enable separate Codex thresholds** to set independent Primary and Regular minimums for the 5-hour and weekly windows. Both default to 50% Primary and 20% Regular. The lower tier wins when both windows are present; a weekly-only response uses the weekly thresholds. Any exhausted window pauses the credential. The account table shows each window’s remaining quota and reset time.

The option is off by default. Only opt-in Codex probes require recognized window durations (18,000 or 604,800 seconds). Malformed or unexpectedly missing windows use the existing consecutive-failure protection. The other strategies and Antigravity keep their existing behavior.

To seed this on a new installation, add these keys under the plugin’s `config.yaml` entry. Each pair must satisfy `1 <= regular < primary <= 100`:

```yaml
codex_window_bands: true
codex_5h_primary_min: 50
codex_5h_regular_min: 20
codex_weekly_primary_min: 50
codex_weekly_regular_min: 20
```

## State storage

The default remains `credential-tier-router/state.json`, relative to the CPA working directory. Override it with `CREDENTIAL_TIER_ROUTER_STATE_PATH`. Existing files and settings defaults are unchanged. Settings saved through the plugin are authoritative; CPA config seeds a new state store only.

### Opt in to PostgreSQL

Set the following on the CPA process and restart it. Keep the DSN in a secret, outside `config.yaml` and the plugin UI.

- `CREDENTIAL_TIER_ROUTER_POSTGRES_DSN`: a dedicated DSN with an explicit host, database and plugin role. Use `sslmode=verify-full` for remote PostgreSQL and connect directly to the writable primary. Transaction and statement pooling are unsupported.
- `CREDENTIAL_TIER_ROUTER_POSTGRES_SCHEMA`: a dedicated schema name such as `credential_tiers`. Use up to 63 lowercase letters, digits or underscores, with no leading digit. `public` and system schemas are disallowed.
- `CREDENTIAL_TIER_ROUTER_POSTGRES_IMPORT` (optional): absolute path to the old `state.json`, used only when the PostgreSQL row does not exist.

Provision the schema and table as a database administrator or migration role. In `psql`, with a pre-created plugin login role named `credential_tiers_runtime`:

```sql
BEGIN;
CREATE SCHEMA credential_tiers;
SET LOCAL search_path TO credential_tiers;
\i sql/postgres.sql
GRANT USAGE ON SCHEMA credential_tiers TO credential_tiers_runtime;
GRANT SELECT, INSERT, UPDATE ON credential_tiers.plugin_state_v1 TO credential_tiers_runtime;
COMMIT;
```

The plugin never creates tables or copies auth documents into its table. The row contains settings, quota snapshots and apply history in the existing JSON format. Protect it as operational data: it contains credential identifiers and quota details. If any PostgreSQL setting is supplied, invalid configuration or database failure never falls back to the local file. A startup failure rejects plugin registration. A database error on the registered writer session blocks further state operations until the plugin restarts; it never reconnects and reuses cached state.

**Why this is separate from CPA's Postgres store:** in CLIProxyAPI v8.1.7, [native ABI v1](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.7/internal/pluginhost/loader_unix.go#L14-L39) gives plugins a host RPC callback and a function to free returned buffers. The [callback dispatcher](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.7/internal/pluginhost/host_callbacks.go#L141-L189) exposes model, HTTP, stream, log, auth, affinity and cooldown operations. It has no plugin state or database API. [`host.auth.save`](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.7/internal/pluginhost/auth_callbacks.go#L118-L135) is for credential writeback. The [internal Postgres store](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.7/internal/store/postgresstore.go#L23-L57) owns host config, auth and cooldown data, plus its [refresh journal](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.7/internal/store/postgres_refresh_journal.go). The plugin uses none of those tables or `PGSTORE_DSN`.

### Migrate and roll back

1. Disable auto-apply in the saved settings, stop the old writer, and back up `state.json`. Point `CREDENTIAL_TIER_ROUTER_POSTGRES_IMPORT` at that snapshot and start one CPA instance with the PostgreSQL settings above. For a fresh installation, leave the import variable unset. Import validates the file and leaves it untouched. Once a row exists, the file is ignored; remove the import variable after verifying the new state, including settings and history.
2. To return to file storage while retaining PostgreSQL changes, stop the writer and export the row as `state.json`. Use a read-capable `psql` connection, for example via a configured service and password file. Write to a temporary file in the state directory and rename it only after a successful, nonempty export:

   ```sh
   umask 077
   state_path=/path/to/credential-tier-router/state.json
   tmp=$(mktemp "${state_path}.XXXXXX")
   if psql 'service=credential_tiers' -XqAt -v ON_ERROR_STOP=1 \
       -c 'SELECT payload FROM credential_tiers.plugin_state_v1 WHERE singleton' > "$tmp" && [ -s "$tmp" ]; then
       mv "$tmp" "$state_path"
   else
       rm -f "$tmp"
       exit 1
   fi
   ```

   If PostgreSQL is unavailable, restore the pre-migration file and expect to lose state changes since the backup. Unset all three PostgreSQL variables, point the file backend at the restored file, and restart. Switching stores does not undo credential priority updates already sent to CPA. Keep the database row and file backups until rollback is verified.

### Writer and scheduler limits

Run exactly one Credential Tiers writer for a set of CPA credentials. A direct PostgreSQL session holds a database-scoped advisory lock per plugin schema for the lifetime of the registered plugin. A contender rejects registration and never starts its scheduler. Settings changes and reconfiguration serialize with manual and automatic probes in PostgreSQL mode; snapshot writes cannot overwrite a newer settings save. During graceful shutdown the plugin cancels automatic work, drains the active probe/apply, then releases the lock. Use stop-then-start upgrades rather than overlapping plugin reloads or rolling replacements.

The lock protects plugin state only. It does not fence `host.auth.save` on the CPA side. The plugin checks its writer session before each auth save, but the database can fail between that check and the host write, or a host write can succeed before the state snapshot fails to commit. A single apply can also partially update credentials. For PostgreSQL failover or moving the writer, stop or fence the old CPA process before starting another and reconcile credential priorities if a write was in flight. Active-active, automatic leader election and failover, and atomic host writeback are unsupported. Do not run a file-backed instance or another schema against the same credential set at the same time.

## Build

Go 1.25 or newer and a C compiler are required for the PostgreSQL driver and CPA's cgo plugin ABI.

```bash
make test
make vet
node --test web/app.test.cjs
make package VERSION=0.1.3
```

The package target writes a platform zip and checksum into `dist/`. The Docker integration suite uses a disposable PostgreSQL container, a loopback-only port and synthetic credentials; it removes the container and its volume on exit. Run the same command on another Docker host:

```bash
bash scripts/test-postgres.sh
```

Set `POSTGRES_TEST_IMAGE` to pin another PostgreSQL 17 image tag or digest.

## Security

- Management API requests require CPA's management key.
- The embedded page reads the Management Center's same-origin saved sign-in state and keeps the decoded key only in JavaScript memory.
- If the Management Center sign-in was not saved, the page asks the user to sign in there with **Remember password** enabled; it never displays a separate key field.
- Auth tokens are read through CPA host APIs and are not returned to the browser.
- The plugin rejects nested or unsafe auth filenames before writeback.
- State files are written with owner-only permissions.

Please report vulnerabilities privately through GitHub's security advisory feature rather than a public issue.

## License

MIT
