#!/usr/bin/env python3
"""Repack a `docker export` tarball as a deterministic rootfs tarball on stdout.

    repack.py <export.tar> <stats.json>

Entries are written in sorted path order as POSIX pax, owned by number only (no user or group
names), with mtimes clamped to SOURCE_DATE_EPOCH. Extended attributes (file capabilities) are kept.
Docker's per-container files are replaced: /.dockerenv is dropped, /etc/hostname, /etc/hosts and
/etc/resolv.conf get a box's defaults. Hard links always point at the first name in sorted order,
so a link never comes before its target.
"""

import io
import json
import os
import sys
import tarfile

REPLACE = {
    "etc/hostname": b"devbox\n",
    "etc/hosts": b"127.0.0.1 localhost\n127.0.1.1 devbox\n::1 localhost ip6-localhost ip6-loopback\n",
}
SYMLINKS = {"etc/resolv.conf": "../run/systemd/resolve/stub-resolv.conf"}
DROP = {".dockerenv"}


def norm(name):
    name = name.lstrip("/")
    while name.startswith("./"):
        name = name[2:]
    return name.rstrip("/")


def main():
    src, stats_path = sys.argv[1], sys.argv[2]
    epoch = int(os.environ["SOURCE_DATE_EPOCH"])
    with tarfile.open(src, "r:") as tin:
        members = {}
        for m in tin.getmembers():
            n = norm(m.name)
            if not n or n in DROP:
                continue
            members[n] = m
        # hard link groups: the first name in sorted order holds the data
        groups = {}
        for n, m in members.items():
            if m.islnk():
                groups.setdefault(norm(m.linkname), []).append(n)
        holder = {}
        for target, links in groups.items():
            names = sorted([target] + links)
            for n in names:
                holder[n] = (names[0], target)

        out = tarfile.open(fileobj=sys.stdout.buffer, mode="w|", format=tarfile.PAX_FORMAT)
        total = 0
        for n in sorted(members):
            m = members[n]
            info = tarfile.TarInfo(n)
            info.mode = m.mode
            info.uid, info.gid = m.uid, m.gid
            info.uname = info.gname = ""
            info.mtime = min(int(m.mtime), epoch)
            info.pax_headers = {k: v for k, v in m.pax_headers.items() if k.startswith("SCHILY.xattr.")}
            data = None
            if n in SYMLINKS:
                info.type, info.linkname = tarfile.SYMTYPE, SYMLINKS[n]
                info.mode = 0o777
            elif n in REPLACE:
                info.type, info.mode = tarfile.REGTYPE, 0o644
                data = REPLACE[n]
            elif n in holder:
                first, target = holder[n]
                if n == first:
                    info.type = tarfile.REGTYPE
                    tm = members[target]
                    info.mode, info.uid, info.gid = tm.mode, tm.uid, tm.gid
                    data = tin.extractfile(tm).read()
                else:
                    info.type, info.linkname = tarfile.LNKTYPE, first
            elif m.isreg():
                info.type = tarfile.REGTYPE
                info.size = m.size
                out.addfile(info, tin.extractfile(m))
                total += m.size
                continue
            else:
                info.type = m.type
                info.linkname = m.linkname
                info.devmajor, info.devminor = m.devmajor, m.devminor
            if data is not None:
                info.size = len(data)
                total += len(data)
                out.addfile(info, io.BytesIO(data))
            else:
                out.addfile(info)
        out.close()
    with open(stats_path, "w") as f:
        json.dump({"entries": len(members), "bytes": total}, f)


if __name__ == "__main__":
    main()
