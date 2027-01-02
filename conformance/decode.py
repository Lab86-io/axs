#!/usr/bin/env python3
"""A second Access screen decoder, written from section 8.5 of SPEC.md and not from
the Go code. It checks itself against screen.json. Standard library only."""
import hashlib, json, os, zlib

BLANK = (1, " ", (0, 0, 0, 0, ""))


class Reader:
    def __init__(self, b):
        self.b, self.at, self.styles = b, 0, []

    def byte(self):
        self.at += 1
        return self.b[self.at - 1]

    def varint(self):
        v = shift = 0
        while True:
            c = self.byte()
            v |= (c & 127) << shift
            shift += 7
            if c < 128:
                return v

    def signed(self):
        v = self.varint()
        return v >> 1 ^ -(v & 1)

    def raw(self):
        n = self.varint()
        self.at += n
        assert self.at <= len(self.b)
        return self.b[self.at - n:self.at]

    def string(self):
        s = self.raw().decode("utf-8")
        assert not any(ord(c) < 0x20 or 0x7F <= ord(c) < 0xA0 for c in s), "control character"
        return s

    def style(self):
        i = self.varint()
        assert i <= len(self.styles)
        if i == len(self.styles):
            self.styles.append((self.varint(), self.varint(), self.varint(), self.varint(), self.string()))
        return self.styles[i]

    def row(self, base):
        row, x = list(base), 0

        def put(width, text, style):
            nonlocal x
            assert x + width <= len(row)
            row[x] = (width, text, style)
            if width == 2:
                row[x + 1] = (0, "", style)
            x += width

        for _ in range(self.varint()):
            v = self.varint()
            x += v >> 2
            style, kind = self.style(), v & 3
            if kind == 0:
                for c in self.string():
                    put(1, c, style)
            elif kind == 1:
                n, c = self.varint(), self.string()
                for _ in range(n):
                    put(1, c, style)
            else:
                assert kind == 2
                width = self.varint()
                put(width, self.string(), style)
        for x, (width, _, style) in enumerate(row):  # half of a wide character
            if width == 2 and (x + 1 == len(row) or row[x + 1][0] != 0) or width == 0 and (x == 0 or row[x - 1][0] != 2):
                row[x] = (1, " ", style)
        return row


def unpack(b):
    return b[1:] if b[0] == 0 else zlib.decompress(b[1:], -15)


def apply(base, change):
    r = Reader(unpack(change))
    s = dict(base, w=r.varint(), h=r.varint(), x=r.signed(), y=r.signed(), modes=r.varint(), shape=r.byte(), keys=r.byte())
    s["bells"] = base["bells"] + r.varint()
    s["history"] = base["history"] + r.varint()
    flags = r.byte()
    if flags & 1:
        s["title"] = r.string()
    if flags & 2:
        s["images"] = [(r.string(), [r.signed() for _ in range(11)]) for _ in range(r.varint())]
    old = base["rows"] if (base["w"], base["h"]) == (s["w"], s["h"]) else [[BLANK] * s["w"]] * s["h"]
    rows = s["rows"] = []
    while len(rows) < s["h"]:
        v = r.varint()
        n, y = v >> 2, len(rows)
        if v & 3 == 0:
            rows += old[y:y + n]
        elif v & 3 == 1:
            src = r.varint()
            rows += old[src:src + n]
        else:
            assert v == 1 << 2 | 2
            rows.append(r.row(old[y]))
    assert len(rows) == s["h"] and r.at == len(r.b)
    return s


def lines(packed):
    r = Reader(unpack(packed))
    out = []
    for _ in range(r.varint()):
        l = Reader(r.raw())
        out.append(l.row([BLANK] * l.varint()))
    return out


def digest(rows):
    return hashlib.sha256("".join(f"{w}|{t}|{fg}|{bg}|{ul}|{at}|{link}\n" for row in rows for w, t, (fg, bg, ul, at, link) in row).encode()).hexdigest()


def text(rows):
    return ["".join(c[1] for c in row).rstrip(" ") for row in rows]


if __name__ == "__main__":
    v = json.load(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "screen.json"), encoding="utf-8"))
    empty = dict(w=1, h=1, rows=[[BLANK]], title="", images=[], bells=0, history=0)
    have = {}
    for f in v["frames"]:
        s = have[f["session"], f["seq"]] = apply(have.get((f["session"], f["base"]), empty), bytes.fromhex(f["change"]))
        where = f"session {f['session']} frame {f['seq']}"
        assert text(s["rows"]) == f["text"].split("\n"), where
        assert (digest(s["rows"]), [s["x"], s["y"]], s["title"], s["modes"]) == (f["cells"], f["cursor"], f["title"], f["modes"]), where
    for i, l in enumerate(v["history"]):
        rows = lines(bytes.fromhex(l["lines"]))
        assert text(rows) == (l["text"] or []) and digest(rows) == l["cells"], f"history {i}"
    print(f"{len(v['frames'])} frames and {sum(len(l['text'] or []) for l in v['history'])} history lines decoded correctly")
