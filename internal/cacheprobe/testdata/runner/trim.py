#!/usr/bin/python3
"""PROBE for #62: are deleted files really gone from the cache disk?

  trim.py text <id> <place>       prints the marker for a place
  trim.py write <id> <dir>        files with the marker: kept, file, small
  trim.py delete <dir>            deletes file and small, as a job would
  trim.py scan <id> <path>...     counts markers per place in devices and folders

The marker is put together here, so that neither this script nor a command line
holds it. Places: env, log, volume, layer (a container's), file (8 MiB, deleted),
small (4 KiB files between files that stay, deleted), kept (stays: the control).
"""
import collections, os, re, stat, subprocess, sys

PLACES = "env log volume layer file small kept".split()
BLOCK = 4096


def text(mark_id, place):
    return "-".join(["pr0be", "m4rk", mark_id, place, "end"])


def blocks(mark_id, place, n):
    return (text(mark_id, place) + "\n").ljust(BLOCK, ".").encode() * n


def write(mark_id, d):
    os.makedirs(d + "/small", exist_ok=True)
    open(d + "/kept", "wb").write(blocks(mark_id, "kept", 64))
    open(d + "/file", "wb").write(blocks(mark_id, "file", 2048))
    for i in range(200):
        open(f"{d}/small/{i:03}-stays", "wb").write(b"." * BLOCK)
        open(f"{d}/small/{i:03}-goes", "wb").write(blocks(mark_id, "small", 1))


def delete(d):
    os.remove(d + "/file")
    for f in os.listdir(d + "/small"):
        if f.endswith("-goes"):
            os.remove(f"{d}/small/{f}")


def find(path, pattern):
    """Yields (offset, place); reads in pieces with an overlap."""
    keep, at, seen = b"", 0, -1
    with open(path, "rb", buffering=0) as f:
        while piece := f.read(8 << 20):
            data = keep + piece
            for m in pattern.finditer(data):
                if (offset := at + m.start()) > seen:
                    seen = offset
                    yield offset, m[1].decode()
            keep = data[-200:]
            at += len(data) - len(keep)


def in_use(device, offset):
    """What the filesystem says about the block a match is in."""
    p = subprocess.run(["debugfs", "-R", f"testb {offset // BLOCK}", device], capture_output=True, text=True)
    return "free" if "not in use" in p.stdout else "used" if "in use" in p.stdout else "unknown"


def scan(mark_id, paths):
    pattern = re.compile(text(mark_id, "(" + "|".join(PLACES) + ")").encode())
    for path in paths:
        if not stat.S_ISDIR(os.stat(path).st_mode):
            n, first = collections.Counter(), {}
            for offset, place in find(path, pattern):
                n[place] += 1
                first.setdefault(place, offset)
            gone = PLACES[:-1]
            print("device", " ".join(f"{p}={n[p]}" for p in PLACES), "blocks=" + ",".join(
                f"{p}:{in_use(path, o)}@{o}" for p, o in first.items()),
                f"deleted={'some' if any(n[p] for p in gone) else 0} kept={'some' if n['kept'] else 0}",
                f"not_found={','.join(p for p in PLACES if not n[p]) or 'none'}")
            continue
        shown = 0
        for root, dirs, files in os.walk(path):
            for name in files:
                f = os.path.join(root, name)
                if not stat.S_ISREG(os.lstat(f).st_mode):
                    continue
                if (n := collections.Counter(place for _, place in find(f, pattern))) and (shown := shown + 1) <= 8:
                    print("file", " ".join(f"{p}={n[p]}" for p in PLACES if n[p]), f"path={f!r}")
        print(f"files with_a_marker={shown}")


command, args = sys.argv[1], sys.argv[2:]
if command == "text":
    print(text(*args))
elif command == "scan":
    scan(args[0], args[1:])
else:
    {"write": write, "delete": delete}[command](*args)
