BrieFS Utils
===========

![The briefs-utils logo - a pelican wearing briefs (aka The Pelican's Briefs), but holding a hammer.](images/briefs-utils-logo-1.png)

The filesystem utils for BrieFS (`mkfs.briefs`, `fsck.briefs`, `fuse.briefs`, `resize.briefs`).

mkfs.briefs
-----------

Creates new BrieFS volumes. It formats new filesystems with the on-disk v0.9.0
format: the packed directory trie layout plus a B+ tree extent index for files
with more than eight extents. Inodes include a `user_flags` field that stores
chattr/lsattr-visible flags (sync, dirsync, immutable, append-only, nodump,
noatime).

```
NAME:
   mkfs.briefs - Create a new BrieFS filesystem

USAGE:
   mkfs.briefs [global options] DEVICE

VERSION:
   v0.9.8

DESCRIPTION:
   Create a new BrieFS filesystem on DEVICE.  BrieFS is an extents-and-tries Linux filesystem.  mkfs.briefs writes the on-disk v0.9.0 format: a packed directory-trie layout, a B+ tree extent index for files with more than eight extents, and a user_flags inode field exposing chattr/lsattr flags (sync, dirsync, immutable, append-only, nodump, noatime). The on-disk format includes a per-inode snapshot sequence stamp (in the reserved tail of the 512-byte inode image) that orders journal-record replay against inode-table slots; mkfs zeroes it, which replay treats as unversioned/always-apply.

GLOBAL OPTIONS:
   --size int, -s int          filesystem size in blocks (default: 0)
   --block-size int, -b int    block size in bytes (default: 4096)
   --inode-size int, -I int    inode size in bytes (default: 512)
   --journal-size int, -j int  journal size in blocks (0 = auto: scale with volume size) (default: 0)
   --label string, -L string   filesystem label (default: "BRIEFS")
   --inode-ratio int           blocks per inode (one inode per N blocks) (default: 8)
   --uuid string, -U string    Specify a UUID for the new volume.
   --force, -f                 force overwrite of an existing filesystem
   --help, -h                  show help
   --version, -v               print the version
```

fsck.briefs
-----------

The idea with `fsck.briefs` is that it will repair broken, mangled, and mutilated BrieFS volumes. It performs a growing list of consistency checks, including CRC32C verification of journal records and B+ tree extent index nodes, structural validation of those B+ trees (high-key monotonicity, child-pointer range/level, leaf prev/next linkage, cross-leaf key ordering, extent-count agreement), validation of the packed directory trie pages used by BrieFS 0.7.0+, validation of inode extended-attribute chains (magic, header version, used_size, CRC32C, entry bounds, continuation blocks, and chain length/loop detection), validation of inode `generation` and `user_flags` values, and preservation of the `user_flags` field used for chattr/lsattr flags. On resized volumes it additionally validates the resize layout: the explicit `data_region_start` and `inode_table_offset2` superblock fields must be paired with their incompat bits and inside the volume, region 2 must contain nothing but the table (with every free slot zeroed — stale inode magic there is the phantom-iget hazard), and file extents must not overlap either table region.

Repairs are organized into phases, selectable with `--repair-only` (comma-separated):

* `allocator` — rebuild the block/inode allocator bitmaps from the blocks actually in use.
* `btrees` — recompute and rewrite B+ tree extent-index node checksums (CRC-only; no structural change).
* `btree-rebuild` — fully rebuild a damaged B+ tree extent index from its surviving extents, dropping to inline extents when ≤8 remain.
* `btree-orphan` — free orphan B+ tree node blocks left behind by a torn split. Destructive, so it is **opt-in only and not included in `all`**.
* `extents` — rebuild tree-backed files' B+ tree extent indexes minimally packed; data extents themselves are never merged (a no-op on an already-minimal tree).
* `trie` — compact directory trie pages.
* `links` — repair inode link counts.

`--repair` with no `--repair-only` runs `all`, which is `allocator,btrees,btree-rebuild,extents,trie,links` (everything except `btree-orphan`). `--optimize` is an alias for `--repair --repair-only=trie,extents` — safe compaction of directory tries and extent indexes with no allocator rewrite and no B-tree rebuild.

As a safety guard, `fsck.briefs` refuses a default `--repair` when any inode has an unrecoverable B+ tree extent index, since rebuilding the allocator would free that inode's blocks and lose data; the non-allocator phases (`--optimize`, or `--repair-only` without the `allocator` token) are not destructive and may still proceed.

```
NAME:
   fsck.briefs - Check and repair a BrieFS filesystem

USAGE:
   fsck.briefs [global options] DEVICE

VERSION:
   v0.9.8

DESCRIPTION:
   Check and, with --repair, fix a BrieFS filesystem on DEVICE.  fsck.briefs verifies journal-record and B+ tree checksums, validates directory-trie pages, inode extended-attribute chains, and inode link counts, and can rebuild the allocator bitmaps and B+ tree extent indexes, compact directory tries, and repair link counts.  Repairs are phased and selectable with --repair-only.

GLOBAL OPTIONS:
   --verbose, -V             report every diagnostic (lifts the per-check caps) and print extra scan detail
   --repair, -r              attempt to repair found errors
   --repair-only string      run only selected repair phases (comma-separated: allocator,btrees,btree-rebuild,btree-orphan,extents,trie,links; default all)
   --optimize                safe compaction only (alias for --repair --repair-only=trie,extents)
   --assume-yes, -y          do not ask for confirmation before modifying the volume
   --no, -n                  read-only check; do not attempt repairs (default mode, made explicit for fsck(8) -n)
   --preen, -p               non-interactive repair; alias for --repair --assume-yes
   --type string, -t string  filesystem type (accepted for fsck(8) compatibility; ignored)
   --help, -h                show help
   --version, -v             print the version
```

resize.briefs
-------------

An offline grow tool for BrieFS volumes: `resize.briefs [options] DEVICE`
grows a volume in place, either to fill the device (`--size`, default) or to
an explicit size, and with `--inodes N` also extends the volume's inode
capacity. The on-disk mechanics: the journal relocates to the new tail, the
allocator pool is rebuilt in the freed space (the old journal region plus the
new device space become data blocks — the data region start never moves, so
every extent stays valid), and with `--inodes` the inode bitmap pyramid is
rebuilt at the new capacity while the inodes beyond the first table region
land in a second, zeroed table region (`inode_table_offset2`, gated by an
incompat bit), so existing inode numbers — and NFS generation-based file
handles — stay valid. The resize is crash-atomic at the superblock flip: an
interruption before the flip leaves the old layout fully valid (the
empty-journal precheck — the tool refuses a volume whose journal is not
clean — is what protects the old journal window, since on a small grow the
new journal region lands inside it), after it the new layout is durable.
Shrinking is not supported; a mounted or non-cleanly-unmounted volume is
refused.

Additional guards from the post-ship validation round: a data-only grow
(`--size`/whole device) of an inode-extended volume is refused, because
region 2 of the inode table is absolutely addressed and lies in the growth
path; `--no-grow-data` truly grows only the inode map (the target is the
minimum that hosts the new regions — it refuses to run without `--inodes`
and refuses `--size` as a contradiction); the allocator's free count is
checked against the superblock before the flip, not only after; and a
never-mounted resized volume passes fsck (the tool writes the mkfs-style
initial checkpoint into the relocated journal window, so the window always
carries valid magic). See `man resize.briefs` for the full contract.

fuse.briefs
-----------

A FUSE bridge for BrieFS so you can mount BrieFS volumes without the commitment of loading and/or battling with a kernel module. The FUSE bridge is **read-write** (full kernel parity) but **experimental**: it implements all directory and file operations (create, mkdir, unlink, rmdir, link, symlink, mknod, rename with renameat2 EXCHANGE/WHITEOUT), extended attributes (user/trusted/security), POSIX ACLs, fileattr/chattr (FS_IOC_GETFLAGS/SETFLAGS, FS_IOC_FSGETXATTR/FSSETXATTR), fallocate (all five modes: KEEP_SIZE preallocate with unwritten extents, PUNCH_HOLE, ZERO_RANGE, COLLAPSE_RANGE, INSERT_RANGE), FITRIM and FS_IOC_{GET,SET}FSLABEL, setattr (chmod/chown/utimes/truncate), killpriv (suid/sgid + security.capability stripping), and XFS-style forced shutdown (`XFS_IOC_GOINGDOWN` — the same `LOGFLUSH`/`NOLOGFLUSH`/`DEFAULT` flags the kernel module supports, used by xfstests `src/godown` and `xfs_io -c shutdown`; after shutdown, data writes fail `EIO` and the mount reports read-only, matching the kernel's semantics). Like the kernel's `meta_shield`, it reserves B+ tree metadata for unwritten extents, so converting a preallocated block to written cannot ENOSPC on a full filesystem. It also ports the kernel journal write path to Go and replays the journal on mount, making FUSE-written volumes crash-consistent and recoverable (a crashed/dirty volume remounts with the same consistency the kernel module provides) and kernel-mountable. The 2026-09 full-suite round closed at 349 PASS / 33 FAIL / 0 HANG with every
residual failure triaged. In 2026-12 the bridge additionally received the
kernel's crash-replay corruption fixes that postdated the port — the
generic/335 trie-block exclusion set, the generic/392 pinned-root
adopt-don't-zero, and stamp-wins xattr finals — closing the bridge-side
classes of the kernel-fixed 335/392/455 families; the replay-oriented
subset (003 029 030 032 321 322 547 640 475 011) now runs 11 PASS / 1 FAIL
(the pre-existing atime gap, generic/003) / 1 not-run. A full-suite re-run
since the backports is still pending; see the `xfstests-fuse-status.md`
document for the complete pass/fail record and known issues.

### Mounting with `mount -t fuse.briefs`

`mount -t fuse.briefs <dev> <mnt>` works once the `mount.fuse.briefs` helper
is installed in a directory `mount(8)` searches (`/sbin` or `/usr/sbin` —
**not** `/usr/local/sbin`). `make install` places it in `/usr/sbin` by default
(override `SBINDIR=` otherwise). The helper is a thin wrapper that
backgrounds the `fuse.briefs` daemon and waits for the mount to come up:

```
$ sudo make install
$ sudo mount -t fuse.briefs /dev/vdb1 /mnt/briefs
$ ls -a /mnt/briefs
.  ..  ...
$ sudo umount /mnt/briefs
```

No kernel module and no `umount` helper are needed: `umount <mnt>` goes
through the kernel FUSE unmount path, which delivers DESTROY to the daemon so
it checkpoints the journal and exits cleanly. (`mount -t fuse.briefs` is a
pure userspace mount; the BrieFS kernel module need not be loaded.)

```
NAME:
   fuse.briefs - Mount a BrieFS filesystem image via FUSE

USAGE:
   fuse.briefs [global options]

VERSION:
   v0.9.8

DESCRIPTION:
   Mount a BrieFS filesystem image as a FUSE filesystem.  The bridge is read-write with full kernel parity: all directory and file operations, extended attributes, chattr/fileattr, renameat2 (EXCHANGE/WHITEOUT), fallocate, setattr, and killpriv.  It ports the kernel journal to Go and replays it on mount, so FUSE-written volumes are crash-consistent and kernel-mountable.  The bridge is experimental; see xfstests-fuse-status.md for the xfstests pass/fail record.

GLOBAL OPTIONS:
   --image string, -i string                    filesystem image file or block device
   --mountpoint string, -m string               mount point directory
   --debug, -d                                  enable FUSE debug output
   --mount-opts mount -t fuse.briefs -o <opts>  comma-separated mount options to apply to the FUSE mount (as forwarded by mount.fuse.briefs from mount -t fuse.briefs -o <opts>); [no]suid/[no]dev/[no]exec override the kernel-parity defaults, anything unrecognized is passed to the kernel mount, which rejects it
   --help, -h                                   show help
   --version, -v                                print the version
```

On-disk format codegen
---------------------

Every persisted struct lives in the `briefs/` package with a gendisk marker
(`//go:briefs-disk size=N`, or `//go:briefs-disk packed size=N` for structs
whose C layout is packed/unaligned). The `cmd/gendisk` tool — run via
`//go:generate` and the Makefile `generate` target, which is a build
prerequisite for `mkfs`/`fsck`/`fuse` — emits little-endian
`MarshalBinary`/`UnmarshalBinary`/`Size` methods plus a compile-time size
assertion that pins each struct to its kernel `BUILD_BUG_ON` size. Any layout
drift becomes a build or generation failure, so the on-disk layer is guarded
automatically and no package keeps a hand-rolled copy of a persisted layout.

RELATED
-------

* [BrieFS](https://github.com/ctdk/briefs): The actual BrieFS kernel module.

LICENSE
-------

The briefs-utils are licensed under the terms of the MIT license. See the LICENSE file for details.

AUTHOR
------

Jeremy Bingham <jbingham@gmail.com>

COPYRIGHT
---------

Copyright (c) 2026, Jeremy Bingham
