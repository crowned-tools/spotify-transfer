"""Builds rsrc_windows_amd64.syso (the crowned logo as the exe's icon).  Run from the project folder."""
import struct

def pngs():
    d = open("tools/crowned-logo.ico", "rb").read()
    out = []
    for i in range(struct.unpack_from("<H", d, 4)[0]):
        w, _, _, _, _, _, n, off = struct.unpack_from("<BBBBHHII", d, 6 + 16 * i)
        out.append((w or 256, d[off:off + n]))
    return out

def build():
    icons = pngs()
    # GRPICONDIR + entries (ids 1..n)
    grp = struct.pack("<HHH", 0, 1, len(icons))
    for i, (s, data) in enumerate(icons):
        grp += struct.pack("<BBBBHHIH", s % 256, s % 256, 0, 0, 1, 32, len(data), i + 1)

    # Resource tree: type -> name -> language -> data
    RT_ICON, RT_GROUP_ICON, LANG = 3, 14, 0x0409
    leaves = [(RT_ICON, i + 1, d) for i, (_, d) in enumerate(icons)] + [(RT_GROUP_ICON, 1, grp)]
    types = {}
    for t, n, d in leaves:
        types.setdefault(t, []).append((n, d))
    tids = sorted(types)

    def dir_header(n):
        return struct.pack("<IIHHHH", 0, 0, 0, 0, 0, n)

    # layout: root dir, type dirs, name dirs, then data entries, then data
    root_size = 16 + 8 * len(tids)
    type_dirs, name_dirs = [], []
    off = root_size
    for t in tids:
        type_dirs.append(off)
        off += 16 + 8 * len(types[t])
    for t in tids:
        for _ in types[t]:
            name_dirs.append(off)
            off += 16 + 8
    entries_off = off
    n_leaves = sum(len(v) for v in types.values())
    off += 16 * n_leaves
    data_offs = []
    blob = b""
    for t in tids:
        for n, d in types[t]:
            data_offs.append(off + len(blob))
            blob += d + b"\0" * ((-len(d)) % 8)

    sec = bytearray()
    sec += dir_header(len(tids))
    for i, t in enumerate(tids):
        sec += struct.pack("<II", t, 0x80000000 | type_dirs[i])
    li = 0
    for i, t in enumerate(tids):
        sec += dir_header(len(types[t]))
        for n, _ in types[t]:
            sec += struct.pack("<II", n, 0x80000000 | name_dirs[li]); li += 1
    relocs = []
    li = 0
    for t in tids:
        for n, d in types[t]:
            sec += dir_header(1)
            sec += struct.pack("<II", LANG, entries_off + 16 * li); li += 1
    li = 0
    for t in tids:
        for n, d in types[t]:
            relocs.append(len(sec))  # OffsetToData needs an RVA relocation
            sec += struct.pack("<IIII", data_offs[li], len(d), 0, 0); li += 1
    sec += blob

    # COFF object: one .rsrc section with ADDR32NB relocations
    nsec, hdr = 1, 20
    sec_hdr = 40
    raw_ptr = hdr + sec_hdr
    reloc_ptr = raw_ptr + len(sec)
    sym_ptr = reloc_ptr + 10 * len(relocs)
    coff = struct.pack("<HHIIIHH", 0x8664, nsec, 0, sym_ptr, 1, 0, 0)
    name = b".rsrc\0\0\0"
    coff += name + struct.pack("<IIIIIIHHI", 0, 0, len(sec), raw_ptr, reloc_ptr, 0, len(relocs), 0, 0xC0000040)
    coff += bytes(sec)
    for r in relocs:
        coff += struct.pack("<IIH", r, 0, 3)  # IMAGE_REL_AMD64_ADDR32NB against symbol 0
    # symbol table: .rsrc section symbol
    coff += name + struct.pack("<IhHBB", 0, 1, 0, 3, 0)
    coff += struct.pack("<I", 4)  # empty string table
    open("rsrc_windows_amd64.syso", "wb").write(coff)
    print("wrote rsrc_windows_amd64.syso", len(coff), "bytes")

build()
