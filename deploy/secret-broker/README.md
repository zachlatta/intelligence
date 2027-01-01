# Secret broker deployment

`intelligence secret-broker` hands catalog secrets to V2 runs (README, Secret broker (V2)). It is
the same binary and image as the server, run as its **own container** on the server's host, so
that a bug or a compromise in the server's web surface reaches the broker's policy-checked API but
not its keys or its Vaultwarden account.

## The container

| Setting | Value |
| --- | --- |
| Source | This repository's `Dockerfile` (the server's image) |
| Command | `secret-broker` (the image's entrypoint is `intelligence`) |
| Network | None it listens on: the broker opens no port. It needs to reach Postgres, and `bw serve` on its own loopback |
| Socket | A volume mounted at `/run/intelligence-secret-broker` in the broker, the server and the gateway, and nowhere else |
| Health check | `intelligence secret-broker` answers `GET /healthz` on the socket; for example `curl --unix-socket /run/intelligence-secret-broker/broker.sock http://broker/healthz` from a container that shares the socket |

The socket is mode 0660: give the three containers one group that owns the volume, so nothing else
on the host can connect.

## Environment

| Variable | What |
| --- | --- |
| `BROKER_DATABASE_URL` | The app's database as the broker's own role. Put the same URL in the server's `SECRET_BROKER_DATABASE_URL`: the server creates the role on its next start. The broker refuses the owner's URL, the read-only role, or any role that can delete rows or write a column that is not the broker's to write (`secretBrokerWrites` in `internal/db/secret_broker.go`). |
| `BROKER_SEALING_KEY` | 32 random bytes in base64 (`openssl rand -base64 32`). Seals the broker's upstream roots. Never the server's `INTELLIGENCE_SECRETS_KEY`, which must not be set here (the broker refuses to start with it). |
| `BROKER_SOCKET` | Optional; default `/run/intelligence-secret-broker/broker.sock`. |
| `BROKER_VAULTWARDEN_URL` | `bw serve` on loopback, for example `http://127.0.0.1:8087`. Anything off loopback is refused. |
| `BROKER_VAULTWARDEN_ACCOUNT` | The broker's own Vaultwarden account address. The broker refuses to read when `bw` is signed in as anyone else. |
| `BROKER_VAULTWARDEN_PASSWORD` or `BROKER_VAULTWARDEN_PASSWORD_FILE` | That account's master password, to unlock `bw serve`. A container secret, never in Git. |
| `BROKER_VAULTWARDEN_COLLECTION` | Optional; the run-secrets collection's id. Items outside it are refused. |
| `BROKER_GITHUB_APP_ID` | Optional; the GitHub App's numeric id, for the github_app engine. Its private key is a sealed root (below), never an environment variable. |
| `BROKER_GITHUB_API_URL` | Optional; default `https://api.github.com`. Only for GitHub Enterprise; https only. |
| `BROKER_PDW_URL` | Optional; PDW's origin (`https://…`; `http` only on loopback), for the pdw engine. The broker must reach it. |

Without the `BROKER_VAULTWARDEN_*` variables the broker still starts; catalog fetches answer 503.
Without `BROKER_PDW_URL`, or without an account's `pdw_issuer` root, PDW calls answer 503.
Without `BROKER_GITHUB_APP_ID` it starts with no github_app engine; GitHub token requests answer 503.

## The audit

What the broker does is in `audit` (`secret.*`). A broker from before that table writes `secret_events`, and refuses to
start when its role may write `audit`. So its role gets that right only in the release of the server that drops
`secret_events`, and that release comes after the one of the broker that knows `audit`:
`SELECT version, capabilities FROM secret_broker_status` has `audit` in the capabilities of the broker that runs. Until
then the trigger `bridge_secret_events` copies each row over, and such a broker goes on through the change by itself.

## Before its role may write more

At its start the broker compares its role's rights with the columns it knows, and stops when there is one more. Every right to
write is given by column (`TestANewColumnIsNotTheSecretBrokersToWrite`), so a migration may add a column to any table but
`secret_events`, which goes. Never
give the role a whole table to write: the next column of that table would stop the broker. Before a migration gives
`intelligence_secret_broker` another column to write, add it to `secretBrokerWrites` and deploy the broker from `main`. It
reports that it checks by column as `role_by_column` in `secret_broker_status.capabilities`:

`SELECT version, seen_at, 'role_by_column' = ANY (capabilities) FROM secret_broker_status`

## Vaultwarden

`bw serve` runs beside the broker in the same network namespace (a sidecar from the Bitwarden CLI),
signed in once with `bw config server <vault>` and `bw login` as the broker's account. The broker
unlocks it with the master password when it is locked, and syncs it hourly.

Manual steps, once, before the first catalog entry:

1. Create a dedicated Vaultwarden account for the broker. It is not the shared agents account.
2. Create a collection for run secrets and share it with that account only. Copy into it only the
   items runs use.
3. Set the variables above on the broker's container, then catalog each item and grant it from the
   browser (`POST /api/secret-catalog`, `POST /api/secret-grants`). Mark anything that costs money
   `sensitivity: spend`, so each use waits for an approval.

## Upstream roots

`intelligence secret-broker put-root -account <id> -name <name>` seals the value on stdin with
`BROKER_SEALING_KEY` into `secret_broker_roots`: the PDW issuer token as `pdw_issuer`, and the
GitHub App's private key (PEM) as `github_app_key`. Run it in the broker's container, so the value
never passes through the server.

## PDW

Once, with PDW's master secret (Zach): mint the issuer and let it assert the workflows whose
mutation-policy grants should follow their runs, then seal it in the broker and catalog it:

1. `pdw token create --name intelligence-issuer --scope issuer --ttl 183d --assert workflow:<id> …`
   (`pdw token principals <issuer id> workflow:<id> bot:<slug> …` changes the list later: it
   replaces the whole list, so name every principal to keep).
2. In the broker's container, pipe the printed token to
   `intelligence secret-broker put-root -account <id> -name pdw_issuer`, and set `BROKER_PDW_URL`.
3. From the browser: `POST /api/secret-catalog {"name":"pdw","engine":"pdw","sensitivity":"low"}`,
   then grant it (`POST /api/secret-grants`, `"access":"read"` to keep a grant read-only).

## GitHub App

Manual steps, once, before the first run gets a token:

1. Create a GitHub App owned by Zach. Give it only repository permissions **Contents: read and
   write** and **Metadata: read** (mandatory). Never Workflows, Administration, Secrets or Actions
   write: the broker asks for less, and GitHub cannot give a token more than the App has.
2. Install it on the owner (`zachlatta`; `hackclub` needs an org admin) with **Only select
   repositories**: the installation is the outer bound of what any run can reach.
3. Generate a private key, seal it in the broker's container
   (`intelligence secret-broker put-root -account <id> -name github_app_key < app.pem`), then delete
   the downloaded file. Set `BROKER_GITHUB_APP_ID` and restart the broker.
4. Protect `main` with a repository ruleset (no force push or deletion; on production repositories,
   pull requests only). Make the App a bypass actor only where runs land on `main` directly: its land
   token (`contents:write`) is minted only for the run holding the land lease, and only the gateway
   holds it; containers get read tokens.

## Rotation

- `BROKER_SEALING_KEY`: put each root again with the new key (`put-root`), then switch the key.
  Live GitHub tokens sealed with the old key cannot be deleted early after the switch; they expire
  within the hour.
- The GitHub App key: generate a new one on GitHub, `put-root -name github_app_key` it, then delete
  the old one on GitHub.
- The PDW issuer: `pdw token revoke <issuer id>` (every child dies with it), mint a new issuer
  (step 1 above) and `put-root` it; runs get new children on their next PDW call.
- The Vaultwarden account's password: change it in Vaultwarden, then in the broker's container
  secret, and restart the broker.
- The database role: change the password in `SECRET_BROKER_DATABASE_URL` and `BROKER_DATABASE_URL`
  together; the server updates the role on its next start.
