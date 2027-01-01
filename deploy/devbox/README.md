# Devbox image, Rescue installer and secure wipe

Burst devboxes are Hetzner auction servers that Intelligence orders when the queue backs up and
cancels when they go idle. This directory holds the parts that run on the box: the root filesystem
image, the installer that puts it on encrypted disks from Hetzner Rescue, and the wipe that runs
before cancellation. Nothing here orders, cancels or touches a real server; the provider code that
does is `internal/devbox/hetzner_robot.go` (Robot provider, below), which embeds the installer and
the wipe from here (`scripts.go`), so a box always runs the scripts these tests cover.

| Path | What it is |
| --- | --- |
| `versions.env` | Every pinned input: base image digest, apt snapshot, vendor versions and sha256s |
| `image/Dockerfile`, `image/rootfs/` | The rootfs: Ubuntu 26.04 LTS with the primary agent host's toolchain |
| `image/build` | Builds the image and writes the artifact, its `.sha256` and its manifest |
| `image/repack.py` | Turns `docker export` into a deterministic tarball |
| `image/scan-secrets` | Fails the build if the rootfs carries a key, token or login |
| `refreshversions/` | Moves the pins in a copy of `versions.env`: Paseo to the proven version, the rest to releases at least a day old |
| `rebuild`, `systemd/` | Refresh, build, smoke-test and publish; the builder's every-two-or-three-days timer |
| `install/devbox-install` | The Rescue installer (LUKS2 over NVMe RAID0, dropbear unlock) |
| `diagnose/devbox-diagnose` | In Rescue, before the wipe: why an unlocked box never joined |
| `wipe/devbox-wipe` | Header destruction, disk wipe and verification, with a JSON result |
| `upload` | Puts an artifact in S3-compatible object storage |
| `bucket` | Creates the private image bucket and checks it is not public |
| `scripts.go` | Embeds the installer, unlock, diagnose and wipe scripts for the Robot provider |
| `vm/` | The QEMU/KVM dry run of install, encrypted boot, unlock and wipe |
| `devbox_test.go` | Unit tests for the scripts (part of the repository's `make test`) |

`make -C deploy/devbox image|rebuild|refresh-versions|bucket|upload|dryrun|test|lint` runs each step.

## The image

`image/build` (Linux, Docker, Go, git, python3, zstd) writes three files to
`.factory-scratch/devbox/out`:

```
devbox-ubuntu-26.04-<apt snapshot date>-<commit>.tar.zst          the rootfs
devbox-ubuntu-26.04-<apt snapshot date>-<commit>.tar.zst.sha256   sha256sum format
devbox-ubuntu-26.04-<apt snapshot date>-<commit>.manifest.json    version, sha256, sizes, inputs
```

The version names the apt snapshot and the commit, so each build of a commit has one name; a
build from uncommitted changes gets `-dirty`. The manifest records the source commit, the base
image digest, the apt snapshot, every tool version, the sha256 of the binaries the build host
supplies, and the commit of each repository checkout in the image.

What is in it, matching the primary agent host:

- Ubuntu 26.04 LTS with the generic kernel, GRUB for BIOS and UEFI, `mdadm`, `cryptsetup` with
  `dropbear-initramfs`, and `systemd-zram-generator` (swap in RAM only, never on the disks).
- The `zrl` user (uid 1000, passwordless sudo, no password login), with `~/dev/<org>/<repo>`
  checkouts so `host_repositories` paths match the primary agent host. The default is this
  repository at the build's commit; `DEVBOX_MIRRORS="org/repo[@ref] ..."` adds more, cloned with
  the build host's git access. Each origin is plain `https://github.com/<org>/<repo>.git` with no
  credentials; the build fails if a checkout's git config carries any.
- UFW: deny all incoming, allow everything in on `tailscale0` and from containers on Docker's default
  bridge (`docker0`: test suites reach the host through `host.docker.internal`), nothing else.
  Networks Docker makes besides that one, V2 run containers' among them, do not reach the host this
  way. OpenSSH listens but only those reach it (keys only, no root login).
- Docker CE with the `local` log driver. Two layers keep containers off the public network:
  `daemon.json` sets `"ip": "127.0.0.1"`, so a plain `-p 8080:80` binds loopback only; and since
  an explicit `-p 0.0.0.0:5432:5432` would still publish (Docker's DNAT and FORWARD rules run ahead
  of UFW), a `DOCKER-USER` rule in UFW's `after.rules` and `after6.rules` drops every new
  connection to a container unless it comes in on `tailscale0` or a Docker bridge. Replies and the
  containers' own outbound traffic pass.
- `/run/devbox-secrets`: a RAM-only tmpfs (`mode=0700`, owned by `zrl`, 16 MiB, `nosuid,nodev,
  noexec`) mounted at boot by `run-devbox\x2dsecrets.mount`. `~/.claude/.credentials.json`,
  `~/.codex/auth.json` and `~/.gemini/antigravity-cli/antigravity-oauth-token` are symlinks to
  `claude-credentials.json`, `codex-auth.json` and `agy-oauth-token` in it, so the subscription
  logins the broker delivers at boot never touch a disk. There is no `cswap`: logins switch by
  swapping those files.
- The PDW agent-sessions uploader, as on the primary agent host
  (`personal-data-warehouse-agent-sessions-upload.service`, a user unit running `pdw ingest
  agent-sessions --watch 300s`). Its env file, `/run/devbox-secrets/pdw-ingest.env`, comes with the
  box's first lease sync when the server has an upload key; until then the unit is skipped, and its
  `.path` unit starts it when the file appears (Session uploads, below).
- Tailscale, Go, Node, Bun, uv, a JDK (21), gh, git-lfs, Postgres, poppler-utils, `tesseract` (with English) and
  `heif-convert` with its HEVC decoder (repositories' own test suites read text in pictures and decode
  HEIC photos), `claude` (native binary),
  `codex` and `paseo` (npm), all at the primary agent host's versions, and a full browser for
  repositories' own browser tests (Google Chrome, as `google-chrome` and `chromium`), at the version
  pinned in `versions.env`. `agy` and `pdw` have no public pinned
  download, so the build copies them from its own `PATH` (or `DEVBOX_AGY`/`DEVBOX_PDW`) and
  records their sha256. `agy` updates itself. `pdw` does until the box
  reads PDW through the server (PDW, below), which serves no `pdw` releases: from then on it stays at
  the version it has.
- `intelligence` built from the commit, at `~/.local/bin/intelligence` (the host client, a user
  unit) and `/usr/local/lib/intelligence/intelligence` (the probe). Both units start only once
  provisioning writes `~/.config/intelligence/host.env` and `/etc/intelligence/probe.env`.
- `devbox-wipe` at `/usr/local/sbin/devbox-wipe` for the live header erase at teardown.

Zero baked secrets: the build deletes OpenSSH and dropbear host keys, the snakeoil TLS key, the
machine id and every initramfs, and `image/scan-secrets` then fails the build on any secret-only
file (host keys, CLI logins, git and cloud credentials, Tailscale state, Intelligence host keys),
a non-empty machine id, or a private key or token in the text of configuration and home files.
Per-box keys are made by the installer; credentials arrive at boot into RAM (`/run/devbox-secrets`).
The only credential paths in the image are the three dangling login symlinks into that tmpfs, and
`scan-secrets` allows exactly those links with exactly those targets.

Reproducibility: the base image is pinned by digest, apt reads `snapshot.ubuntu.com` at
`APT_SNAPSHOT`, npm resolves dependencies as published before `NPM_BEFORE`, every vendor download
is checked against its sha256, and the tarball is repacked with sorted entries, numeric owners and
mtimes clamped to the commit time. So a rebuild resolves exactly the same package and tool
versions, and two exports of one built image pack to identical bytes. A rebuild from scratch is
not promised to be byte-identical: package scripts write some dates and generated caches (the
password-change day in `/etc/shadow`, for one). To move to newer packages, bump the snapshot and
the versions together.

## Hosting the image

The image lives in a private bucket in Hetzner Object Storage on the devboxes account. Boxes fetch
it with a short-lived presigned URL and check it against the sha256 from the manifest.

The object storage keys (and the Robot login) are never committed and never typed into a command
line. On a workflow run, the orchestrator asks Zach for them with `intelligence workflow ask
--secret` and agents pass them on with `intelligence secret env`:

```
intelligence secret env --run <id> AWS_ACCESS_KEY_ID='Object Storage access key' \
  AWS_SECRET_ACCESS_KEY='Object Storage secret key' -- \
  env S3_ENDPOINT=https://fsn1.your-objectstorage.com S3_BUCKET=<bucket> deploy/devbox/bucket create
intelligence secret env --run <id> AWS_ACCESS_KEY_ID='...' AWS_SECRET_ACCESS_KEY='...' -- \
  env S3_ENDPOINT=https://fsn1.your-objectstorage.com S3_BUCKET=<bucket> deploy/devbox/upload
```

`bucket create` makes the bucket with a private ACL if it is not there (a bucket that answers 403
belongs to another account, and it stops), then does what `bucket check` does: the keys reach the
bucket, and an unsigned listing is refused, so nothing in it is public. `DRY_RUN=1` prints the plan.

`upload` checks the artifact against its `.sha256`, refuses to overwrite a version that is already
there (`FORCE=1` replaces it), and puts the tarball, then the manifest, then the `.sha256` under
`S3_PREFIX` (default `devbox/`): a `.sha256` object means the upload finished. The credentials come
from the environment only and reach curl on stdin, never as arguments. `DRY_RUN=1` prints the plan.
It signs with curl's SigV4 in a single PUT, so an artifact must be under 5 GiB.

## Rebuilding the image

The image goes stale: the box's Paseo, agent CLIs and packages fall behind the primary agent
host's, and a box whose Paseo lists a different model catalog refuses hires the rest of the fleet
takes (Paseo before 0.17 lists Antigravity models only as flat `gemini-4-neon-medium`; hires that
name `gemini-4-neon` with a thinking level then fail with "Model or thinking unavailable"). So a
permanent host rebuilds it every Monday, Wednesday and Friday (`systemd/devbox-image-rebuild.timer`)
with `rebuild`:

1. `intelligence paseo proven-version` names the newest Paseo a machine has proven (below), and
   `refreshversions` writes a copy of `versions.env` to `.factory-scratch/devbox/` with that Paseo and
   every other input at its newest release that is at least a day old: the apt snapshot and npm
   cutoff (that day's midnight), Codex, Claude Code's stable channel, Go, Node (same major), Bun, uv, Docker CE,
   Tailscale, Chrome and the `ubuntu` base digest, each sha256 from its vendor (Go, Docker CE,
   Tailscale, Chrome and the base digest have no release time to read, so they take the newest). A source it cannot read
   keeps its pin, with a warning. The committed `versions.env` stays the baseline.
2. `image/build` builds from that copy (`DEVBOX_VERSIONS`); the version ends in `-v<hash of its
   pins>`, and the manifest records every version.
3. The built image must run `paseo`, `codex`, `claude` and `chromium` at the pinned versions, with
   Paseo at least `MinDevboxPaseoVersion` (`internal/hostclient/paseoversion.go`), and pass
   `image/check-ocr-heic`: `tesseract` has English and `heif-convert` decodes a HEIC picture.
4. `intelligence paseo proven-version --installed <what the image's paseo --version said>` asks again:
   an image whose Paseo is older than the proven version, or not proven, is not published.
5. `intelligence devbox-image publish <manifest>` publishes it through the image catalog (below).

**Which Paseo is proven** is the same question for this image and the run image
(`deploy/runtime/rebuild`), and docs/hosts-and-scheduling.md, "The Paseo version of new images", has the
answer. When there is none the rebuild stops before it builds, and the active image stays. A version
proven within a day of its release waits for a later build, as npm installs nothing newer than the
cutoff.

To set up a builder: the host must be enrolled (`~/.config/intelligence/host.env` and `host.key`),
have Docker, Go, git, make, python3, zstd, `agy` and `pdw`, and be named in the server's
`DEVBOXES_IMAGE_PUBLISHERS`. Clone the repository to `~/.local/share/intelligence-devbox-image`, put
the host's `PATH` (and any `DEVBOX_MIRRORS`, `DEVBOX_AGY`, `DEVBOX_PDW`) in
`~/.config/intelligence/devbox-image-rebuild.env`, install the two units from `systemd/` as user
units, enable the timer and enable lingering. `systemctl --user start devbox-image-rebuild` runs one
now; `journalctl --user -u devbox-image-rebuild` has its log.

## The image catalog

`images` (readable with `/api/sql`; those of `kind = 'devbox'`) holds every published build and which one is active (`status`);
new boxes install the active image, and `DEVBOXES_IMAGE_KEY`/`DEVBOXES_IMAGE_SHA256` only while none
is. Publishing never moves the pointer before the upload checks out:

- `POST /api/devbox-images` (the build's `manifest.json` as the body) records the build as
  `uploading` and answers presigned PUT URLs (2 hours) for the tarball, the manifest and the
  `.sha256`, so the builder never holds the object storage keys. A version that is or was active is
  never overwritten (409).
- `POST /api/devbox-images/{version}/activate` checks the bucket (the tarball's size is the
  manifest's, the `.sha256` object names the manifest's hash), then, in one transaction, retires
  the active image and activates this one. A retired image activates again as a rollback
  (`intelligence devbox-image activate <version>`).
- It answers with the images due to be pruned (`pruning`), and prunes them after that: retired images beyond the newest `DEVBOXES_IMAGE_KEEP` (default 2), retired at
  least 3 hours ago (past a presigned image URL's hour and a whole Create), and builds registered a
  day ago and never activated, lose their objects (`.sha256` first) and become `pruned`. A deletion
  that fails is logged, says why in `last_error`, and is tried again after 5 and 30 seconds. One that
  still fails, or that a restart of the server cut short, stays `retired` (or `uploading`) until the
  next activation deletes it. An image cannot be activated while it is being deleted.
  `intelligence devbox-image` waits up to 15 seconds and prints what became of each, from `/api/sql`.
- `published_by` is the host that registered the build and `activated_by` the one that last activated
  it. Each registration and activation is also recorded in `audit` (`devbox_image.register`,
  `devbox_image.activate`: version, sha256, host and the image it retired), in the same transaction.
  Activating the active image changes and records nothing, and a refused upload check only sets
  `last_error`.

Both routes take only a host key, and only from a permanent (not ephemeral) host named in
`DEVBOXES_IMAGE_PUBLISHERS` (comma-separated; empty: nobody may publish), so a devbox can never pick
the image boxes install.

## Installing from Rescue

Run as root in Hetzner Rescue (the provider copies the script over SSH):

```
devbox-install --yes --image-url '<presigned URL>' --image-sha256 <sha256> \
  --unlock-key 'ssh-ed25519 AAAA... intelligence-unlock' --hostname devbox-<id> \
  [--disk /dev/nvme0n1 --disk /dev/nvme1n1] [--ip dhcp] [--overlay DIR] \
  [--unlock-script /root/devbox-unlock] < passphrase
```

Hetzner's `installimage` cannot put a custom tarball on LUKS2 with a chosen cipher and a dropbear
unlock, so this script does that step itself with the tools Rescue has:

1. Each disk (default: every NVMe disk) gets GPT: BIOS boot (1 MiB), ESP (256 MiB), `/boot`
   (1 GiB), and the rest for RAID. Only the first disk's ESP and `/boot` are used. They hold the
   stock kernel, the initramfs and the unlock public key: no secrets and no user data.
2. `mdadm` RAID0 over the RAID partitions (speed over redundancy: the box is ephemeral).
3. LUKS2, `aes-xts-plain64` with a 512-bit key, Argon2id, 4 KiB sectors; ext4 for `/`.
4. The image is downloaded into the new encrypted filesystem and its sha256 checked before
   anything is extracted. A mismatch stops the install with nothing installed.
5. fstab, crypttab, mdadm.conf, a fresh machine id, fresh OpenSSH and dropbear host keys, the
   dropbear authorized key (forced to `devbox-unlock`, no forwarding), GRUB for BIOS and UEFI,
   and an initramfs that brings up the network (`ip=dhcp`, or a static `--ip`) for dropbear.
   `install/devbox-unlock` (beside the installer, or `--unlock-script`) goes into the initramfs
   through a hook, as dropbear's forced command.
   The image's own `lsinitramfs`, run in the installed root, then checks that every initramfs
   carries `cryptroot-unlock`, `devbox-unlock` and the dropbear host key (`devbox-install check-initramfs` runs
   that check alone). Rescue's Debian `unmkinitramfs` lists the initramfs too, but the listing is
   read whole before it is searched: piped into `grep -q` under `pipefail`, it dies of SIGPIPE
   ("cpio failed") and a file that is there reads as missing.

The passphrase is one line on stdin (send 64 hex characters of a 256-bit random key). It stays in
the shell's memory: never in a file, an argument or the environment. The script prints JSON with
the LUKS and RAID UUIDs, the image sha256 and the dropbear and OpenSSH host public keys, which the
unlocker pins. After the reboot out of Rescue, the box waits in its initramfs:

```
printf '%s' "$passphrase" | ssh -o StrictHostKeyChecking=yes -o UserKnownHostsFile=<pinned> root@<box>
```

runs `devbox-unlock`, which hands stdin to `cryptroot-unlock`; that passes every byte on as the
passphrase (so no trailing newline), and the box boots. When dropbear answers before cryptsetup
asks for the passphrase, `cryptroot-unlock` exits 1 with `Try again later`, `Timeout reached while
waiting for askpass` or nothing at all, without reading it; the provider retries those until the
boot timeout, and stops at a refused key. cryptroot runs `askpass | cryptsetup open`; if that
cryptsetup exits before it reads a key (its error goes only to the console), askpass, which blocks
every signal, waits forever, cryptroot never tries again and `cryptroot-unlock` exits 1 silently on
every attempt (the first live Auction tests ended this way). `devbox-unlock` notices askpass
waiting with no cryptsetup, opens the volume itself with stdin, so cryptsetup's own error comes
back if it fails, and on success ends the stuck askpass and cryptroot script so the boot goes on.
On any failure it adds a `state:` line (crypttab, source device, askpass, cryptsetup, mdstat) to
stderr, which the provider logs and keeps in the error. Argon2id is set to about 1 second: the key is random, so a slow PBKDF
adds nothing, and `cryptroot-unlock` stops waiting after 10 seconds. A reboot locks it again,
and nothing on disk can unlock it.

## Teardown wipe

```
devbox-wipe header --live          on the box before teardown: destroy the LUKS header under /
devbox-wipe wipe DISK...           in Rescue: release, zero headers, nvme format, verify
devbox-wipe verify DISK...         only verify
```

`wipe` closes dm-crypt mappings and stops md arrays on the disks (zeroing the LUKS header on the
way), zeroes RAID superblocks, then tries `nvme format --ses=2` (crypto erase, if the controller's
FNA bit 2 says it can), then `--ses=1` (user data erase), then `blkdiscard`, verifying after each
and stopping at the first that verifies. Verification needs, on every disk: `cryptsetup isLuks`
fails on the disk and each partition, `blkid -p` finds nothing, and reads return only zeros (the
first and last 64 MiB and a 1 MiB sample every 1/256th of the disk). The result is one JSON object
on stdout (and `--json FILE`); `wipe_method` is the weakest method any disk needed, as recorded in
`devbox_instances.wipe_method`, or `none` if a disk did not verify. Exit 0 only when every disk
verified.

## Robot provider

`internal/devbox/hetzner_robot.go` is the `hetzner_auction` `Provider` for the devboxes Robot
account. It is tested against a fake Robot webservice and a fake box (`internal/devbox/*_test.go`);
it has never placed a real order. `RobotProviderFromEnv` reads its settings, the credentials only
from the environment (`DEVBOXES_ROBOT_USER`, `DEVBOXES_ROBOT_PASSWORD`, `DEVBOXES_S3_ENDPOINT`,
`DEVBOXES_S3_BUCKET`, `DEVBOXES_S3_ACCESS_KEY_ID`, `DEVBOXES_S3_SECRET_ACCESS_KEY`,
`DEVBOXES_IMAGE_KEY` and `DEVBOXES_IMAGE_SHA256` (both or neither: the image while the catalog has
none active), `DEVBOXES_IMAGE_PUBLISHERS`, `DEVBOXES_IMAGE_KEEP`, `DEVBOXES_SERVER_URL` (default `PUBLIC_URL`) and
`DEVBOXES_TAILSCALE_AUTH_KEY`; the function's comment lists the rest).

- **Enrollment** (`internal/devbox/enroll.go`) is the overlay every box gets. `Provision` mints the
  box's host key (`ibk_...`), stores only its hash in `host_keys` and hands the key to `Create` in
  the request, which installs it with the rest and keeps nothing:
  `~zrl/.config/intelligence/host.env` (`HOST_SERVER`, `HOST_NAME`, `HOST_DEVBOX_WIPE=on`) and
  `host.key` (0600, `zrl`), which start the `intelligence-host` user unit;
  `/etc/intelligence/probe.env`, which starts the probe; and the Tailscale join. The server and the
  box's SSH are reachable only on the tailnet (UFW allows in only `tailscale0` and the box's own containers), so the auth key goes in
  `/etc/intelligence/tailscale-authkey` (0600, root), and a `tailscaled` drop-in
  (`tailscaled.service.d/devbox-join.conf`) runs `tailscale up --auth-key=file:... --hostname=<host>`
  when `tailscaled` starts and deletes the key file once the box has joined. The key must be a
  reusable, ephemeral, pre-approved auth key with a tag (such as `tag:devbox`) whose ACL lets the box
  reach the server's HTTPS port: ephemeral, so a cancelled box leaves the tailnet on its own.
- **Agent egress.** With `DEVBOXES_AGENT_PROXY_URL` (`http://<host>:<port>`, an HTTP CONNECT proxy
  on the tailnet, on a US network), `host.env` also has `HOST_AGENT_PROXY` (and
  `HOST_AGENT_NO_PROXY` from `DEVBOXES_AGENT_NO_PROXY`). The host client then starts every agent with
  the proxy variables in its Paseo env (`hostclient.AgentProxyEnv`), so `claude`, `codex` and `agy`
  reach their providers from the proxy's network, through a plain TCP tunnel that keeps each CLI's own
  TLS. Nothing else on the box gets them: git, Docker, apt and uv stay direct, and `NO_PROXY` keeps
  an agent's own tools direct for the hosts they fetch from. The tag's ACL must also let the box
  reach the proxy's port. Checked offline (a recording proxy, `docker run --network none`): all three
  CLIs send every request through `HTTPS_PROXY` and resolve no provider name themselves; agy's
  language server runs inside the agy process (on loopback), and agy reads `HTTPS_PROXY`, not
  `grpc_proxy`.
- **Device.** Every box of an account presents the same synthetic device to each provider: the
  reconciler makes it once per account (`settings`, scope `devbox`, key `device_ids`; random) and the overlay writes
  `~zrl/.claude.json` (`machineID`, `userID`; 0600), `~zrl/.codex/installation_id` and
  `~zrl/.gemini/antigravity-cli/installation_id` (0644) before the first boot. Each CLI keeps the
  ones it finds, and a leased login's own `CODEX_HOME` or agy `HOME` links them in.
- **Readiness gate, repositories & git credentials.** Once a box connects to Intelligence, it moves
  to `verifying` (hidden from host pickers and workflow admission) until all four checks pass:
  Paseo connected, required providers (`claude`, `antigravity` including `gemini-4-neon`) available,
  requested repositories cloned and reported in `host_repositories`, and git credentials able to
  fetch and push. The model checks catch catalog drift rather than hide it: `gemini-4-neon` must be
  listed under exactly that ID with its thinking levels (the flat `gemini-4-neon-high` of Paseo
  before 0.17 does not count), the box's Paseo must be at least `MinDevboxPaseoVersion` (0.17.0),
  and every enabled model group the permanent hosts online now serve must have at least one of its
  members (provider, model, thinking) on the box, the same test hire eligibility applies. A single
  `claude` or `antigravity` model missing from a group that still has another does not hold the box
  back, since the queue sends it no run that needs the model: the `providers` check's detail names
  it. Claude models are not left to the image: Paseo's built-in list is fixed per release, and a
  permanent host may have newer models added by hand to its Paseo config, so provisioning writes
  every Claude model the account's permanent hosts offered in the last day into the box's
  `~/.paseo/config.json` (`additionalModels`). Claude Code passes a model id it does not know
  straight through, so this does not wait for a newer Claude Code in the image. Set
  `DEVBOXES_GITHUB_TOKEN` (delivered to RAM tmpfs via `/api/broker/leases/sync` only for active
  ephemeral devboxes), plus optional `DEVBOXES_GIT_USER_NAME` and
  `DEVBOXES_GIT_USER_EMAIL`. Repositories can be chosen at proposal/approval time (defaulting to
  queued runs and pending run proposals) or added on a running box via `POST /api/devboxes/{id}/repos`,
  `/hosts#devboxes`, or `intelligence hosts add-repo <host> <repo> [--dir <path>]` (and re-checked
  with `intelligence hosts verify <host>`). A `ready` box is also asked to clone the repositories of
  the account's runs still queued on other hosts that may go to a box (up to four a tick, each
  retried after 5 minutes), since a run moves only to a box that has its repository. These extras are
  not added to the box's `repos`, so one that fails does not make it unready. Only work listed in
  `settings` (scope `devbox_work`) goes to a box by itself, and never a run whose project is still to be found
  (the README's Burst devboxes and logins).
- **PDW.** With `DEVBOXES_PDW_ISSUER_TOKEN` (a PDW delegated issuer) set on the server, each box's
  `pdw` reads PDW through the server, which holds the box's PDW token and refuses every tool that
  writes. The box gets only a key of its own in its lease sync, written RAM-only and linked from
  `~/.config/pdw/config.json`, replaced often and ended at teardown (`internal/pdwtokens`; the
  README's Subscription broker). Its session uploader reaches PDW (`DEVBOXES_PDW_URL`, else
  `PDW_URL`) directly. Placement does not count on this access: which work may use a box is still
  the list in `settings` (scope `devbox_work`).
- **Session uploads.** With `DEVBOXES_PDW_INGEST_SECRET` (PDW's upload-only signing key) and
  `DEVBOXES_PDW_INGEST_ACCOUNT` (the account the uploads are filed under; `pdw ingest
  agent-sessions` refuses to run without one) set on the server, each box sends its agents' Claude
  Code, Codex, pi and Antigravity sessions to PDW (`DEVBOXES_PDW_URL`, else `PDW_URL`) as they are
  written. The lease sync gives the key to active burst devboxes only, never to a long-lived host,
  and the host client writes it RAM-only as `pdw-ingest.env` (`PDW_API_URL`, `PDW_INGEST_SECRET` and
  `AGENT_SESSIONS_ACCOUNT`), which starts the uploader unit. The server refuses to start on a key
  shorter than 32 characters, or one equal to another PDW token it holds (`DEVBOXES_PDW_ISSUER_TOKEN`,
  `PDW_SECRET_TOKEN`, `PDW_API_KEY`, `PDW_NOTIFY_KEY`). Unset, boxes send PDW nothing (Session relay, below).
  The teardown of a box that was ever ready, for whatever reason, sends the last sessions before
  anything is revoked: once its runs have ended or been evacuated and their agents stopped, the
  reconciler queues `devbox_upload_sessions`, and the host client stops the uploader and runs `pdw
  ingest agent-sessions --mode incremental` once (at most 90 s). Each try is a line in
  `devbox_instance_events`: `last session upload: sent (12 new lines, 3 session files)`,
  `failed (...)`, `timed out` or `skipped (...)`. A box that was never ready is wiped at once.
  - *Whether a box has sessions is the box's word.* An agent started by hand over SSH is in no server
    record, so each lease sync (every minute, key or no key) says how many session files the box has
    (`session_files`); any at all, or an agent on record, sets `ran_agent_at`. A box with neither is
    still asked at its teardown, and wiped with no notice on its answer that it has no session files,
    normally one 30-second tick later. If it is offline it cannot answer, so it is kept, tried again
    and told of like any other box; if it then answers that it has none, a second notice says so. One
    that did run an agent but has no session files is not confirmed: they are missing.
  - *Only a confirmed upload starts the wipe early.* After anything else the box stays `draining` with
    its leases and is asked again after 1 minute, then 2, 4, 8 and every 10 (`final_upload_retry_at`),
    each try getting up to 2 minutes, the last one starting 2 minutes before the wipe has to.
  - *It counts only when it began after the writers stopped.* What the box sent is not confirmed
    when, since that try was asked for, a run was still on the box, an agent there was at work, a
    command that stops an agent was unfinished or one that gives an agent work had reached the box.
    It is asked again as after a failed try. Nor is it confirmed before the box, connected to its
    Paseo daemon, has reported its agents after its answer: that is looked at again each tick, and
    after two minutes without a word the try has failed too. So an agent that never stops, or a box
    that does not say, holds the box until the wipe has to start and no longer. The first try waits up
    to 2.5 minutes for a stop, less where the wipe is near. An agent started by hand over SSH is not
    seen working: what it writes after the last upload is lost.
  - *The hard end and the spend cap win.* The wipe starts, saved or not, one wipe budget (20 minutes
    on Robot) before `hard_expires_at`, or before the first hour that would cost more than the box's
    spend cap if that is sooner. So a hard-end teardown begins 15 minutes earlier than the wipe needs
    (`UploadRetryMargin`, `final_upload_lead_min`): room for four tries that each hang for 2 minutes,
    or five that fail at once, which outlasts a PDW deploy or a reboot of the box, for 3% of an
    eight-hour box. Placement and a waiting run's page count it. Saving the runs' branches comes
    first and may take a whole wipe budget; a save that hangs through it, or a move home that keeps
    failing, leaves the sessions one try.
    A teardown that begins with no time left (the server was down, say) takes one try of 2 minutes at
    most out of the wipe's budget.
  - *What it can cost.* An idle box that cannot be saved is kept from its idle timeout until then: with
    the defaults (1 hour idle, 8 hours' life, 20 minutes' wipe) at most 6 h 40 min longer than before,
    six more billed hours. A box ordered with a longer life can be kept longer.
    None ever costs more in all than its spend cap ($2.50 by default). While it is kept it adds
    to the month's spend (the monthly limit only refuses new orders) and counts as an active box
    (`max_active`). A box at its hard end or spend cap costs nothing more.
  - *Its owner is told once* (Web Push and the notification feed, `session_notice_at`): after the
    second failed try, with why and until when it can still be saved, or as the wipe starts if there is
    no time for another. If a later try works, a second notice says so.
  - *With no upload key set* the box holds no PDW key, and its sessions go through Intelligence to a
    permanent host instead (Session relay, below), under these same rules. Where no permanent host
    collects them, a box is wiped without waiting, which could not help, and its owner gets the same one notice, unless no agent was seen on it and it said within the last 5 minutes that it
    has no session files. One that has not said lately (it is offline) may have some, so that is told.
  - *What "confirmed" shows* (`sessions_confirmed_at`): PDW answered 2xx to every batch, so its inbox
    has every complete line pdw read from the session files; the host client could open them all, and pdw
    found at least as many as it counts itself (Claude Code, Codex, pi and Antigravity), and not none.
    It does not show that PDW has filed them from its inbox yet, a last line its agent never finished,
    a line that is not JSON or a compressed Codex file that is damaged (pdw skips both, and still counts
    the file), or the sessions of a tool pdw has no reader for. A host
    client from before the count is taken at pdw's word.
  All of this is in the database, so a restarted server goes on where it was, and a box that cannot be
  asked holds up no other. While a box is ready, each lease sync reports whether the uploader runs and
  when it last finished a pass (`devbox_instances.pdw_upload_running`, `pdw_upload_last_pass_at`);
  one that is not running, or has finished no pass for 15 minutes, shows in `pdw_upload_problem` and
  in the box's history, and the box stays ready.
- **Session relay.** Without `DEVBOXES_PDW_INGEST_SECRET`, a box's session files reach a permanent
  host, whose own uploader sends them to PDW with every other agent's. It needs no key but each host's
  own, and `INTELLIGENCE_SECRETS_KEY` on the server.
  1. The box's host client sends each Claude Code, Codex, pi and Antigravity session file, whole, every
     5 minutes if it has grown, and once more for `devbox_upload_sessions` at its teardown. It follows no
     symlink, of a file or of any directory on the way to one. A rollout that Codex compressed is sent
     unpacked, under its first name. With each pass it lists what it has (`burst_session_lists`),
     and at its teardown it looks again each time it asks how far its files are.
  2. The server takes files only from an active burst devbox, as that box's own, and keeps them sealed
     with `INTELLIGENCE_SECRETS_KEY` (`burst_session_copies`, `burst_session_chunks`), as it does a
     run's work on its way home. A longer copy replaces a shorter one, never the other way around.
     A box whose wipe began, or that lost its key, while it sent is refused at the end.
  3. A permanent host that runs containers (`HOST_RUNNER=on`, `HOST_RUNNER_TRANSCRIPTS_DIR` not `off`;
     no laptop) looks for them every 15 seconds, and every 2 while some come. One host has a
     box's new sessions (`burst_session_homes`); another takes over when it has not asked for 5 minutes. A
     session that a host has fetched stays that host's (`burst_session_copies.host`), so no two hosts upload
     the same lines to PDW: what it grew by waits, sealed, until that host is back. Only one that a host
     never confirmed, and that may collect no more (archived, removed, made a laptop), goes to another. The host
     writes each file under `HOST_RUNNER_TRANSCRIPTS_DIR`, following no symlink below it, checks its
     sum, has it on disk, and only then confirms it, and the server deletes its contents. A longer file already
     there stays. A host that may collect no more can neither read nor confirm.
     `<id>` is the box's `devbox_instances.id`, in the form of a run's copies so that the uploader reads them:
     `.claude/projects/intelligence-run-<id>/`, `.codex/sessions/intelligence-run-<id>/YYYY/MM/DD/`,
     `.pi/agent/sessions/intelligence-run-<id>/` and
     `.intelligence/antigravity-sessions/intelligence-run-<id>-<session>/`.
  4. The last upload counts as `sent` once every file is confirmed, and the box is wiped early only if the
     server finds so too: no copy waits here, not even of a file that is gone from the box, and each file
     that the box listed for that upload, or counted since, is saved in its latest version. The retries, pauses, notice, hard end
     and spend cap are those above.

  Limits: 256 MiB a file, 1 GiB and 4,096 files a box. When only files that can never be saved are left (over a
  limit, behind a symlink, or not named as the tool names them) the wipe does not wait for them. One that could
  not be read or unpacked is tried again like any failed upload. What is not saved is told with counts, each file
  once, by its latest version: `1 of 5 session files saved on host-1, 1 more kept sealed in Intelligence
  until a permanent host collects them, 1 only in an earlier version, 2 never sent`. A copy that waits is
  collected after the wipe too, and is deleted 7 days after its box is gone, which the box's history then says.
  Where no permanent host has asked for a day, boxes send nothing and are wiped as with uploads off.
  "Saved" shows that the file is on the permanent host's disk, not that PDW has it yet. No log, event or
  command names a session file or holds any of it.
- **SSH trust material.** `devbox-install` reports the box's Ed25519 host public key and SHA256
  fingerprint, which Intelligence stores on `devbox_instances` and distributes to enrolled fleet
  hosts over their stream (written to `~/.config/intelligence/devbox_known_hosts` and a managed
  block in `~/.ssh/known_hosts`; set `HOST_SYNC_KNOWN_HOSTS=off` to opt out of `~/.ssh/known_hosts`).
  Set `DEVBOXES_TAILNET_DOMAIN` to include MagicDNS FQDNs alongside short names and Tailscale IPs.
  Fleet hosts' public keys (reported in `hosts.ssh_public_key`) plus any extra keys in
  `DEVBOXES_SSH_AUTHORIZED_KEYS` are written to the box's `authorized_keys` during enrollment and
  synced on boot.

Each box is named `<prefix>-YYYYMMDD-<6 hex>` (the UTC approval date and three random bytes): its
Robot `server_name`, `/etc/hostname` and fleet host name. `DEVBOXES_NAME_PREFIX` sets the prefix
(default `devbox`), for example `zrl-devbox` so other people in a shared Hetzner account can tell
what the server is. It must be lowercase letters, digits and hyphens, start and end with a letter
or digit, and be at most 47 characters, so the whole name stays one 63-character DNS label; the
server refuses to start with any other value.

- **Quote** uses the auction's listings (`GET /order/server_market/product`), read at most 5 minutes
  ago. The server reads them again in the background every 4 minutes, and at once when a listing sells
  or Robot refuses an order with 412. The regular refresh uses about 15 requests an hour of the 500 Hetzner
  documents as that request's limit. While that fails it tries again after 30 seconds, then up to 4
  minutes, and a quote that finds no fresh listings reads them itself. When Hetzner refuses the login
  (401 or 403) the background reading waits 10 minutes instead, even when a listing sells: Hetzner
  blocks an address that goes on trying, which would stop orders and cancellations too. It keeps hourly-billed
  NVMe listings without a setup fee, in an allowed location (default `fsn1`, `nbg1`, `hel1`), with
  enough RAM (and a 32 GiB floor) and threads, at or under the price ceiling (default $2.50 / 8 h =
  $0.3125/h). Prices are Robot's euros, the with-VAT figure, at `DEVBOXES_EUR_USD` (default 1.20,
  on the high side). The cheapest wins, or with `preferFast` the best CPU benchmark.
- **Create** checks the approved listing is still for sale. Approval also makes this check
  (`CheckListing`) before recording a box. If the listing sold or Robot refuses the order with
  412, Create tries up to three replacements in total under the same approval. Before each try
  it reads the live market and current cooldowns, then picks the cheapest eligible listing it
  has yet to try. Each replacement must meet the original limits, offer at least the approved
  RAM and thread count, cost at most 10% more per hour and fit the spend cap through hard expiry.
  The worker checks that it still holds the provisioning lease before every order POST.
  The proposal keeps its quote. The instance records the listing bought and its actual rates.
  The order (`addon[]=primary_ipv4`) and Rescue authorize a temporary ed25519 key that is
  removed from Robot when Create returns. Once the order is ready it names the server after the
  host and logs in to the Rescue the server was delivered in, which the order's key is authorized
  in, pinned to the host keys the ready order reports (`host_key`: OpenSSH SHA256 fingerprints as
  unpadded base64, without `SHA256:`). Without them, or if that Rescue does not answer with them, it
  arms a fresh Rescue and hardware-resets into it (see Rescue host keys below). It copies
  `devbox-install` and the optional overlay (enrollment files),
  and runs the installer with a presigned image URL (1 hour), the image sha256 and a fresh unlock
  key. The LUKS passphrase is 32 random bytes as 64 hex characters, in this process's memory only,
  sent on stdin; after the reboot it goes once to the dropbear pinned from the installer's output,
  and every buffer holding it is zeroed before Create returns, but for one copy kept in memory until
  the box joins (Boxes that never join, below). Once the order is ready, before
  anything is installed, Create reports the server through `CreateReq.OnOrdered`, and `Provision`
  records it in `devbox_instances`, so the orphan sweep (which also leaves untracked servers alone
  while an order is still in flight) never wipes or cancels a box mid-install. Create waits for
  delivery for `OrderDeadline` (`OrderTimeout`, default the Create budget less
  `RobotPostDeliveryReserve`, 30 min): Robot usually delivers in 3 to 7 minutes but has taken over
  15. An order still undelivered then fails the box, and the orphan sweep cancels the server if
  Robot delivers it later (for 48 hours, looked up by the order recorded on the row, so on a shared
  account too). The whole Create is bounded to finish before the 45 minute provisioning timeout
  (`CreateTimeout`, default 42 min).
  If installation fails, Create cancels the server. The orphan sweep is the backstop. A box that is
  not ready in 45 minutes keeps in `last_error` the step it was at and its last error.
- **Sold and refused listings.** For each order POST that reports a sold listing or a 412
  refusal, Create clears the market cache and writes `devbox_listing_refusals` before retrying.
  The code is `SOLD_OUT` for a sale and Robot's code (usually `PRECONDITION_FAILED`) for a 412.
  Quotes and orders skip both for 24 hours, even when a replacement succeeds. If the attempts
  run out, Create reports the last 412 if there was one, otherwise `ErrSoldOut`.
- **Account pauses.** Only 412s count. A second within 48 hours without a successful order
  pauses automatic proposals for an hour. Each further 412 doubles the pause up to a day.
  A person can still propose. The server saves `order_placed_at` with the order ID and uses
  that time to end earlier pauses. A later `robot_ready` step on resume leaves it unchanged.
  When provisioning fails, the server checks that its own pause is still current before
  sending one push. It skips the push if another order cleared the pause, a newer pause
  superseded it or the pause expired.
- **Cost and uncertain orders.** Approval reserves the first hour against the monthly limit.
  A confirmed failure before purchase resets `accrued_usd` to zero. A lost response, a 5xx or
  a successful live response without a usable transaction ID stops retries with `ErrMaybeOrdered`.
  The box keeps its estimated cost and `last_error` directs the operator to check Robot.
- **Restarting Create.** The process holds a lease on the row (`create_lease_until`, renewed
  every 10 s for a minute by the database's clock). A clean shutdown before the first order
  POST hands the box over to start ordering. During a POST the process waits for Robot's answer.
  Shutdown between unsuccessful attempts ends provisioning so a restart cannot reset the limit.
  If the process dies with an order in progress and no recorded ID, the lease expires and the
  next process fails the box with `ErrMaybeOrdered`. With a recorded `provider_order_id`, the
  next reconcile claims the row (`create_token`, `create_resumes`) and waits for that order.
  If the server was already delivered, it boots a fresh Rescue and installs again because the
  LUKS passphrase and the first host key died with the process. The 45 minutes count from approval,
  resumes included.
- `DEVBOXES_ROBOT_TEST_ORDERS=1` sends `test=true` with the order and stops there (`ErrTestOrder`).
- **Wipe** first asks the box itself to destroy its LUKS header (`LiveHeaderWipe`, wired to
  `Reconciler.HostHeaderWipe`): it queues `devbox_header_wipe` for the box's host, which the host
  client (only with `HOST_DEVBOX_WIPE=on`) runs as `sudo -n devbox-wipe header --live`, and waits up
  to 2 minutes for the answer. Only teardown queues it; the commands API refuses it. Whatever it
  returns, Wipe then arms Rescue with a temporary key, hardware-resets (see Rescue host keys below), copies `devbox-wipe` and runs `wipe`
  over every disk `lsblk` lists. It succeeds only when the JSON result says every disk verified and
  names `nvme_crypto`, `nvme_user` or `blkdiscard`. The wipe takes minutes, longer than one
  reconcile tick, so it runs on its own context: a call that times out returns `ErrWipeInProgress`
  and the next call collects the same run. A cancelled or unknown server is `crypto_erase_only`.
  Its budget is `WipeBudget`: the wipe job's own timeout (`WipeTimeout`, default 20 min), which
  the reconciler uses in place of its 120 s default.
- **The reconciler runs each wipe as a background job** on its own context, at most one per
  server, shared by teardowns and orphan sweeps, so a wipe never shares a tick's 25 s and Rescue
  is not re-armed while it runs. When the wipe ends, the job records `wipe_method` and cancels the
  server on a fresh context. A quick failure with budget left is retried by the next tick. When
  the budget or the hard cap runs out, the tick cancels the job, which records `crypto_erase_only`
  and cancels anyway (Delete also stops the Robot wipe). A hard-cap teardown starts one wipe
  budget before `hard_expires_at` (and 15 minutes more on boxes that upload their sessions, above),
  so the box is cancelled by its cap; the 15-minute warning push counts down to that teardown, not
  to the cap. When a hard-lifetime or spend-cap
  teardown starts on a box with started V1 runs, the reconciler evacuates them instead of canceling
  outright: it keeps the box in `draining` (holding broker lease revocation and disk wiping) while a
  `devbox_save_branch` command commits any uncommitted work and hands each run's branch to the server
  as a git bundle, within the wipe budget. Nothing is pushed to any remote (docs/architecture.md, Moving a
  run off a burst devbox). Once the branch is stored, the run is re-queued on its home host (the
  permanent host it last came from, else its workflow's), preserving its step, worktree branch and any
  pending reply, with a `moved` event: that host starts the new orchestrator at the saved step, in a
  worktree with the saved work, with handoff context. Then leases are revoked and wiping proceeds.
  A failed save or move is tried again on the next ticks. When the wipe budget is over
  (it counts from `devbox_instances.evacuation_started_at`), the reconciler falls back
  to `CancelWithReason`, which says where the work is, before wiping. Queue placement and admission
  also refuse to re-home, auto-place or start an unlaunched run on any devbox whose remaining
  lifetime (`hard_expires_at` minus wipe budget and that lead) is shorter than the workflow's p75
  succeeded run duration (2-hour floor), preferring newer boxes, and waiting asks on an active devbox display the
  box's teardown time on the run page and in the Needs you tray. A restart loses the jobs;
  the next tick starts them again from the rows.
- **Boxes that never join.** A box that unlocked but never joined the tailnet can say why only in its
  journal, on the encrypted disk the wipe destroys. So the provider keeps one copy of that box's
  passphrase in its own process's memory after Create, never on disk or in the database. It is zeroed
  when the box connects to Intelligence, when it is deleted, once a wipe has used it, or an hour after
  the unlock at the latest, and it is lost when the process ends (every deploy), so a box stuck across
  a deploy is not explained. While it is held, that process could unlock that disk. The wipe, once in
  Rescue and before `devbox-wipe`, copies `diagnose/devbox-diagnose` there and sends it the
  passphrase on stdin. The script opens the volume and mounts its root read-only (`ro,noload`, in a
  mount namespace of its own), and prints whether the Tailscale join file is still there and the last
  journal lines of `tailscaled`, `intelligence-host`, the network units and systemd's warnings. It
  reads no other file. Before anything is kept or logged, `internal/devbox/scrub.go` leaves out PEM
  blocks and every line that names a credential, cuts known token shapes, URL logins and queries,
  environment values and long random-looking runs, and holds the rest to 12 KiB. The result is in the
  box's history: `SELECT at, detail FROM devbox_instance_events WHERE detail LIKE 'Why it never
  joined%'` (the Devboxes section shows its first 500 characters). The look has one try and at most
  90 seconds, or a quarter of the wipe's time left if that is less, and whatever happens to it the
  wipe runs. Leaving `RobotProvider.Diagnostics` unset (`cmd/intelligence/main.go`) turns all of it
  off, and no key then outlives Create.
- **Delete** posts `cancellation_date=now`, `reserve_location=false`; an unknown or already
  cancelled server counts as deleted. **ListActive** lists servers that are not cancelled; on the
  dedicated devboxes account every one is managed, so an order that crashed before it was named is
  swept too (`DEVBOXES_SHARED_ACCOUNT=1`: only servers named `<prefix>-YYYYMMDD-<6 hex>` with this
  install's `DEVBOXES_NAME_PREFIX`, so other people's servers, other prefixes and hand-named
  servers are never touched. The one exception is an unnamed server that an order recorded on one of
  this install's rows delivered after its box was given up on: the sweep looks such orders up for 48
  hours, marks the row (`order_adopted_at`), cancels the server and clears the mark. A server number
  alone is never enough, since Robot reuses a cancelled server's. So an unnamed server whose own
  cancellation failed is left alone there: the box's `last_error` names it, to cancel by hand).
- **Rescue host keys** for a freshly armed Rescue: Robot's docs show every `/boot/{n}/rescue`
  response with `"host_key": []`, and a live activation (2026-12-02) returned none. When activation
  reports none, the provider polls `GET /boot/{n}/rescue` until the activation is consumed (`active`
  false: the reset landed and Rescue booted), then takes the host keys `GET /boot/{n}/rescue/last`
  reports, only for an activation that authorized its own temporary key. Nothing connects to the
  box before then, so the system still running before the reset never gets the installer. Whether
  Robot fills `host_key` there has not been seen on a live server. If it never reports keys, the
  Rescue is refused, and the error carries the last Robot API error.
  `DEVBOXES_RESCUE_ACCEPT_ANY_HOST_KEY=1` trusts the first key instead (off by default).

## VM dry run

`deploy/devbox/vm/dryrun` (Docker and `/dev/kvm`) runs the lifecycle in QEMU inside a container
that gets only `/dev/kvm`, with disk images as files, so nothing touches the host's disks, md or
dm-crypt, and nothing leaves the host:

1. **Install:** a stand-in Rescue (the image's own kernel and tools) refuses a wrong sha256, then
   installs onto two emulated NVMe disks, fetching the image over HTTP from the container.
2. **Boot:** UEFI boots the disks; the harness pins dropbear's host key against the installer's
   output, sends a wrong passphrase (refused), then the right one. The box boots and reports on
   the serial console: root on LUKS2 aes-xts over RAID0, zram swap only, UFW, the secrets tmpfs and
   login symlinks, the PDW uploader (enabled, skipped without its env file), Docker, the toolchain.
   It runs two containers, one with `-p 0.0.0.0:18080:8080` and one with a default `-p`. Its
   public SSH port and the `0.0.0.0` container port must both be closed from outside the VM; then,
   as a control, the box bypasses `DOCKER-USER` for a moment and the same probe must get through. It then destroys its own LUKS header and powers
   off. The disks must not contain the passphrase anywhere.
3. **Wipe:** `verify` must fail on the unwiped disks, a LUKS disk and a disk with non-zero data in
   the middle. After `wipe`, `verify` must pass on all four.

`.factory-scratch/devbox/vm/summary.json` lists each check with its evidence, and `summary.txt`
has one line per check. The test credentials are generated per run.
