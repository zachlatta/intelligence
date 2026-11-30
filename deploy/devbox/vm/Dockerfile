# The VM dry-run runner: QEMU/KVM with UEFI firmware, run by deploy/devbox/vm/dryrun. It needs
# /dev/kvm and nothing else from the host (no privileges, no loop devices, no host md or dm-crypt).
ARG BASE_IMAGE
FROM ${BASE_IMAGE}
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends qemu-system-x86 qemu-utils ovmf openssh-client \
      python3 cryptsetup-bin e2fsprogs zstd tar curl iproute2 gdisk util-linux procps \
 && rm -rf /var/lib/apt/lists/*
