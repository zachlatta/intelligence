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
| `BROKER_DATABASE_URL` | The app's database as the broker's own role. Put the same URL in the server's `SECRET_BROKER_DATABASE_URL`: the server creates the role on its next start. The broker refuses the owner's URL, the read-only role, or any role that can write tables beyond `derived_credentials` and `secret_*`. |
| `BROKER_SEALING_KEY` | 32 random bytes in base64 (`openssl rand -base64 32`). Seals the broker's upstream roots. Never the server's `INTELLIGENCE_SECRETS_KEY`, which must not be set here (the broker refuses to start with it). |
| `BROKER_SOCKET` | Optional; default `/run/intelligence-secret-broker/broker.sock`. |
| `BROKER_VAULTWARDEN_URL` | `bw serve` on loopback, for example `http://127.0.0.1:8087`. Anything off loopback is refused. |
| `BROKER_VAULTWARDEN_ACCOUNT` | The broker's own Vaultwarden account address. The broker refuses to read when `bw` is signed in as anyone else. |
| `BROKER_VAULTWARDEN_PASSWORD` or `BROKER_VAULTWARDEN_PASSWORD_FILE` | That account's master password, to unlock `bw serve`. A container secret, never in Git. |
| `BROKER_VAULTWARDEN_COLLECTION` | Optional; the run-secrets collection's id. Items outside it are refused. |

Without the `BROKER_VAULTWARDEN_*` variables the broker still starts; catalog fetches answer 503.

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
`BROKER_SEALING_KEY` into `secret_broker_roots` (for later engines: a GitHub App key, a PDW issuer
token). Run it in the broker's container, so the value never passes through the server.

## Rotation

- `BROKER_SEALING_KEY`: put each root again with the new key (`put-root`), then switch the key.
- The Vaultwarden account's password: change it in Vaultwarden, then in the broker's container
  secret, and restart the broker.
- The database role: change the password in `SECRET_BROKER_DATABASE_URL` and `BROKER_DATABASE_URL`
  together; the server updates the role on its next start.
