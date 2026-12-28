# The devbox root filesystem. deploy/devbox/image/build runs this with the pinned inputs from
# deploy/devbox/versions.env, exports the container's filesystem and repacks it as a
# deterministic .tar.zst for the Rescue installer (deploy/devbox/install/devbox-install).
#
# Nothing secret goes in: no host keys, no tokens, no machine id. Per-box keys and credentials are
# made on the box by the installer or delivered at boot into RAM (/run).
ARG BASE_IMAGE
FROM ${BASE_IMAGE}

ARG APT_SNAPSHOT
ARG NPM_BEFORE
ARG DOCKER_CE_VERSION
ARG DOCKER_KEY_SHA256
ARG TAILSCALE_VERSION
ARG TAILSCALE_KEY_SHA256
ARG CHROME_VERSION
ARG CHROME_SHA256
ARG UBUNTU_CODENAME
ARG GO_VERSION
ARG GO_SHA256
ARG NODE_VERSION
ARG NODE_SHA256
ARG BUN_VERSION
ARG BUN_SHA256
ARG UV_VERSION
ARG UV_SHA256
ARG CLAUDE_VERSION
ARG CLAUDE_SHA256
ARG CODEX_VERSION
ARG PASEO_VERSION
ARG DEVBOX_USER=zrl

ENV DEBIAN_FRONTEND=noninteractive
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]

# A full system, not a container: restore the docs and man pages the minimal image strips, and
# resolve every package against the fixed archive snapshot. The snapshot server is HTTPS-only and
# the base image has no CA bundle yet, so the first fetch (ca-certificates itself) skips TLS peer
# checks; apt still verifies the archive's signed InRelease and every package's hash.
RUN rm -f /etc/dpkg/dpkg.cfg.d/excludes /etc/apt/apt.conf.d/docker-clean \
 && printf 'APT::Snapshot "%s";\n' "$APT_SNAPSHOT" > /etc/apt/apt.conf.d/50devbox-snapshot \
 && printf 'APT::Install-Recommends "false";\nAPT::Install-Suggests "false";\n' > /etc/apt/apt.conf.d/50devbox-norecommends \
 && apt-get -o Acquire::https::Verify-Peer=false update \
 && apt-get -o Acquire::https::Verify-Peer=false install -y ca-certificates \
 && apt-get update \
 && apt-get install -y curl gnupg

# Docker CE and Tailscale come from their vendors' repositories, pinned by version and key hash.
RUN install -d -m 755 /etc/apt/keyrings \
 && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
 && echo "$DOCKER_KEY_SHA256  /etc/apt/keyrings/docker.asc" | sha256sum -c - \
 && curl -fsSL "https://pkgs.tailscale.com/stable/ubuntu/${UBUNTU_CODENAME}.noarmor.gpg" -o /usr/share/keyrings/tailscale-archive-keyring.gpg \
 && echo "$TAILSCALE_KEY_SHA256  /usr/share/keyrings/tailscale-archive-keyring.gpg" | sha256sum -c - \
 && echo "deb [arch=amd64 snapshot=no signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${UBUNTU_CODENAME} stable" > /etc/apt/sources.list.d/docker.list \
 && echo "deb [snapshot=no signed-by=/usr/share/keyrings/tailscale-archive-keyring.gpg] https://pkgs.tailscale.com/stable/ubuntu ${UBUNTU_CODENAME} main" > /etc/apt/sources.list.d/tailscale.list \
 && apt-get update

# The boot chain (kernel, GRUB for BIOS and UEFI, mdadm, LUKS2 with dropbear remote unlock, zram)
# and the primary agent host's toolchain that comes from the archive.
RUN apt-get install -y \
      linux-image-generic initramfs-tools systemd systemd-sysv systemd-resolved systemd-timesyncd \
      systemd-zram-generator udev dbus dbus-user-session kmod netplan.io iproute2 iputils-ping \
      grub-pc-bin grub-efi-amd64-bin grub2-common efibootmgr \
      cryptsetup cryptsetup-initramfs dropbear-initramfs mdadm \
      nvme-cli gdisk dosfstools e2fsprogs util-linux \
      openssh-server sudo ufw iptables nftables locales tzdata less vim-tiny tmux htop rsync \
      git git-lfs gh build-essential pkg-config jq unzip zstd xz-utils file procps psmisc lsof \
      python3 python3-venv poppler-utils tesseract-ocr libheif-examples libheif-plugin-libde265 \
      postgresql postgresql-client openjdk-21-jdk-headless \
      "docker-ce=${DOCKER_CE_VERSION}" "docker-ce-cli=${DOCKER_CE_VERSION}" containerd.io \
      docker-buildx-plugin docker-compose-plugin \
      "tailscale=${TAILSCALE_VERSION}" \
 && locale-gen en_US.UTF-8

# A full browser for repositories' own browser tests, as google-chrome and chromium:
# Chrome's own .deb, since Ubuntu's chromium packages only install a snap, which cannot run in a
# container. It is the full browser, not the headless shell. The defaults file keeps its installer
# from adding an apt source that would move it off the pin.
RUN printf 'repo_add_once="false"\nrepo_reenable_on_distupgrade="false"\n' > /etc/default/google-chrome \
 && curl -fsSLo /tmp/chrome.deb "https://dl.google.com/linux/chrome/deb/pool/main/g/google-chrome-stable/google-chrome-stable_${CHROME_VERSION}_amd64.deb" \
 && echo "$CHROME_SHA256  /tmp/chrome.deb" | sha256sum -c - \
 && apt-get install -y /tmp/chrome.deb \
 && ln -s google-chrome-stable /usr/bin/chromium \
 && rm -f /tmp/chrome.deb

# Language toolchains and agent CLIs, from upstream release artifacts checked against versions.env.
RUN cd /tmp \
 && curl -fsSLo go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
 && echo "$GO_SHA256  go.tgz" | sha256sum -c - && tar -C /usr/local -xzf go.tgz \
 && ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/ \
 && curl -fsSLo node.txz "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-x64.tar.xz" \
 && echo "$NODE_SHA256  node.txz" | sha256sum -c - \
 && tar -C /usr/local --strip-components=1 --no-same-owner -xJf node.txz --exclude='*/CHANGELOG.md' --exclude='*/README.md' --exclude='*/LICENSE' \
 && curl -fsSLo bun.zip "https://github.com/oven-sh/bun/releases/download/bun-v${BUN_VERSION}/bun-linux-x64.zip" \
 && echo "$BUN_SHA256  bun.zip" | sha256sum -c - && unzip -q bun.zip \
 && install -m 755 bun-linux-x64/bun /usr/local/bin/bun && ln -s bun /usr/local/bin/bunx \
 && curl -fsSLo uv.tgz "https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/uv-x86_64-unknown-linux-gnu.tar.gz" \
 && echo "$UV_SHA256  uv.tgz" | sha256sum -c - && tar -xzf uv.tgz \
 && install -m 755 uv-x86_64-unknown-linux-gnu/uv uv-x86_64-unknown-linux-gnu/uvx /usr/local/bin/ \
 && curl -fsSLo claude "https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases/${CLAUDE_VERSION}/linux-x64/claude" \
 && echo "$CLAUDE_SHA256  claude" | sha256sum -c - && install -m 755 claude /usr/local/bin/claude \
 && npm install -g --no-fund --no-audit --before="$NPM_BEFORE" \
      "@openai/codex@${CODEX_VERSION}" "@getpaseo/cli@${PASEO_VERSION}" \
 && rm -rf /tmp/* /root/.npm

# The devbox user, at uid 1000 like on the primary agent host (the base image's ubuntu user is removed first).
RUN userdel -r ubuntu 2>/dev/null || true \
 && useradd -m -u 1000 -U -s /bin/bash -G sudo,docker "$DEVBOX_USER" \
 && passwd -l "$DEVBOX_USER" \
 && printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$DEVBOX_USER" > "/etc/sudoers.d/90-$DEVBOX_USER" \
 && chmod 440 "/etc/sudoers.d/90-$DEVBOX_USER" \
 && install -d -m 755 /var/lib/systemd/linger && touch "/var/lib/systemd/linger/$DEVBOX_USER"

# Binaries the build host supplies (the intelligence client built from this commit; agy and pdw,
# which have no public pinned download), with their sha256 recorded in inputs.sha256.
COPY inputs/ /tmp/inputs/
RUN cd /tmp/inputs && sha256sum -c inputs.sha256 \
 && install -d -m 755 /usr/local/lib/intelligence /usr/share/devbox \
 && install -m 755 intelligence /usr/local/lib/intelligence/intelligence \
 && install -d -o 1000 -g 1000 "/home/$DEVBOX_USER/.local" "/home/$DEVBOX_USER/.local/bin" \
 && install -o 1000 -g 1000 -m 755 intelligence agy pdw "/home/$DEVBOX_USER/.local/bin/" \
 && cp inputs.sha256 /usr/share/devbox/inputs.sha256 \
 && rm -rf /tmp/inputs

# Repository checkouts in ~/dev/<org>/<repo>, the paths host_repositories records on the primary agent host.
COPY --chown=1000:1000 mirrors/ /home/${DEVBOX_USER}/dev/
COPY mirrors.lock /usr/share/devbox/mirrors.lock
ARG DEVBOX_VERSION
RUN printf 'DEVBOX_VERSION=%s\n' "$DEVBOX_VERSION" > /etc/devbox-release

# Configuration: firewall (UFW, which also lets containers on Docker's default bridge reach the host,
# as test suites do through host.docker.internal; V2 run containers have networks of their own; and
# DOCKER-USER so published container ports are tailscale-only),
# Docker, zram, network, units, the RAM-only secrets mount with the CLI login symlinks into it
# (subscription logins arrive there at boot), the wipe script.
COPY rootfs/ /
COPY devbox-wipe /usr/local/sbin/devbox-wipe
RUN chmod 755 /usr/local/sbin/devbox-wipe /usr/local/sbin/devbox-firstboot \
 && chmod 600 /etc/netplan/50-devbox.yaml \
 && ufw --force reset >/dev/null \
 && ufw default deny incoming && ufw default allow outgoing && ufw default deny routed \
 && ufw allow in on tailscale0 comment 'tailscale only' \
 && ufw allow in on docker0 comment 'containers on the default bridge' \
 && cat /usr/share/devbox/ufw-after.rules >> /etc/ufw/after.rules \
 && cat /usr/share/devbox/ufw-after6.rules >> /etc/ufw/after6.rules \
 && sed -i 's/^ENABLED=.*/ENABLED=yes/' /etc/ufw/ufw.conf \
 && rm -f /etc/ufw/*.rules.[0-9]* /etc/ufw/*.rules.*_[0-9]* \
 && systemctl enable devbox-firstboot.service intelligence-probe.service ufw.service 'run-devbox\x2dsecrets.mount' \
      docker.service tailscaled.service ssh.service systemd-networkd.service systemd-resolved.service \
 && systemctl disable postgresql.service \
 && systemctl --global enable intelligence-host.service paseo.service \
      personal-data-warehouse-agent-sessions-upload.service personal-data-warehouse-agent-sessions-upload.path \
 && home="/home/$DEVBOX_USER" \
 && install -d -o 1000 -g 1000 -m 700 "$home/.claude" "$home/.codex" "$home/.gemini" "$home/.gemini/antigravity-cli" \
 && ln -s /run/devbox-secrets/claude-credentials.json "$home/.claude/.credentials.json" \
 && ln -s /run/devbox-secrets/codex-auth.json "$home/.codex/auth.json" \
 && ln -s /run/devbox-secrets/agy-oauth-token "$home/.gemini/antigravity-cli/antigravity-oauth-token" \
 && chown -h 1000:1000 "$home/.claude/.credentials.json" "$home/.codex/auth.json" \
      "$home/.gemini/antigravity-cli/antigravity-oauth-token"

# Strip everything per-machine or per-build: host keys (OpenSSH and dropbear, made per box by the
# installer; the snakeoil TLS key, made at first boot), machine id, initramfs images (the installer builds them with the box's crypttab),
# apt lists, caches and logs.
RUN rm -f /etc/ssh/ssh_host_* /etc/dropbear/initramfs/dropbear_*_host_key* /etc/dropbear/dropbear_*_host_key* \
      /etc/ssl/private/ssl-cert-snakeoil.key /etc/ssl/certs/ssl-cert-snakeoil.pem \
      /boot/initrd.img* /var/lib/dbus/machine-id /var/cache/ldconfig/aux-cache \
 && : > /etc/machine-id \
 && apt-get clean && rm -rf /var/lib/apt/lists/* /var/cache/apt/*.bin /var/cache/debconf/*-old \
      /var/lib/dpkg/*-old /root/.cache /root/.npm /tmp/* /var/tmp/* \
 && find /var/log -type f -delete \
 && find / -xdev -name __pycache__ -type d -prune -exec rm -rf {} + \
 && printf 'devbox\n' > /etc/hostname
