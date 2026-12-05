#!/usr/bin/env python3
"""Generates tsv-v2.svg, the TSV v2 file structure schematic.

Run: python3 docs/gen_schematic.py && rsvg-convert docs/tsv-v2.svg -o docs/tsv-v2.png
"""
import html
import os

W, H = 2400, 1440
BG = "#121212"
SALMON, BLUE, ORANGE, GREEN, PURPLE, TEAL, GREY, WHITE = (
    "#ff8787", "#4dabf7", "#ff922b", "#51cf66", "#b197fc", "#3bc9db", "#868e96", "#e9ecef")
FONT = "JetBrains Mono, monospace"

out = []


def add(s):
    out.append(s)


def text(x, y, s, color=WHITE, size=18, anchor="start", weight="normal", italic=False):
    st = ' font-style="italic"' if italic else ""
    add(f'<text x="{x}" y="{y}" fill="{color}" font-size="{size}" font-family="{FONT}" '
        f'text-anchor="{anchor}" font-weight="{weight}" xml:space="preserve"{st}>{html.escape(s)}</text>')


def lines(x, y, rows, color=WHITE, size=17, gap=24, **kw):
    for i, r in enumerate(rows):
        text(x, y + i * gap, r, color, size, **kw)


def box(x, y, w, h, color, fill=None, dash=False, rx=4, sw=2.5):
    f = f"url(#hatch-{fill})" if fill else "none"
    d = ' stroke-dasharray="10 7"' if dash else ""
    add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{rx}" fill="{f}" stroke="{color}" stroke-width="{sw}"{d}/>')


def arrow(d, color, sw=2.5, dash=False):
    da = ' stroke-dasharray="9 7"' if dash else ""
    mid = color.strip("#")
    add(f'<path d="{d}" fill="none" stroke="{color}" stroke-width="{sw}"{da} marker-end="url(#ah-{mid})"/>')


colors = [SALMON, BLUE, ORANGE, GREEN, PURPLE, TEAL, GREY, WHITE]
add(f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" viewBox="0 0 {W} {H}">')
add("<defs>")
for c in colors:
    n = c.strip("#")
    add(f'<pattern id="hatch-{n}" width="9" height="9" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">'
        f'<rect width="9" height="9" fill="{c}" fill-opacity="0.07"/>'
        f'<line x1="0" y1="0" x2="0" y2="9" stroke="{c}" stroke-opacity="0.35" stroke-width="2"/></pattern>')
    add(f'<marker id="ah-{n}" viewBox="0 0 12 12" refX="10" refY="6" markerWidth="11" markerHeight="11" orient="auto-start-reverse">'
        f'<path d="M1,1 L11,6 L1,11" fill="none" stroke="{c}" stroke-width="2"/></marker>')
add("</defs>")
add(f'<rect width="{W}" height="{H}" fill="{BG}"/>')

# Title
text(W / 2, 70, "TSV v2 (Time Series Video) file structure", SALMON, 44, "middle", "bold")
text(W / 2, 112, "one camera · one hour · events and video in the same file", GREY, 22, "middle", italic=True)
text(80, 190, "cam1/2026-12-05/15.tsv", TEAL, 22, weight="bold")
text(400, 190, "← path is computed from (camera, time): no lookup table", GREY, 18, italic=True)

# ---- Top: whole file -------------------------------------------------------
TY, TH = 240, 120
box(60, TY - 14, 2280, TH + 28, WHITE, sw=1.5, rx=2)
text(80, TY - 24, "SEARCH REGION  64 KiB", PURPLE, 20, weight="bold")
box(80, TY, 470, TH, PURPLE, PURPLE.strip("#"))
lines(100, TY + 36, ["header · summary", "chunk dir · event table"], PURPLE, 18, 30)


def chunk(x, w, label, open_=False, pattern="KPPPPKPPPPKPPPP"):
    text(x, TY - 24, label, BLUE if not open_ else GREY, 20, weight="bold")
    box(x, TY, w, TH, BLUE if not open_ else GREY, None if open_ else BLUE.strip("#"), dash=open_)
    box(x + 8, TY + 8, 34, TH - 16, TEAL, TEAL.strip("#"), sw=2)  # preamble
    cx = x + 50
    step = (w - 60) / len(pattern)
    for c in pattern:
        if c == "K":
            box(cx, TY + 14, step - 4, TH - 28, ORANGE, ORANGE.strip("#"), sw=2)
        else:
            box(cx, TY + 34, step - 4, TH - 68, BLUE, None, sw=1.5)
        cx += step


chunk(570, 470, "CHUNK 0  15:00:00")
chunk(1060, 520, "CHUNK 1  15:01:00", pattern="KPPPPPKPPPPPKPPPPP")
chunk(1600, 330, "CHUNK 2  15:02:00", pattern="KPPPPKPPPP")
text(1965, TY + 70, "· · ·", GREY, 30, "middle")
chunk(2010, 310, "CHUNK n (writing)", open_=True, pattern="KPPPPKPP")
text(2330, TY + TH + 52, "append-only →", GREY, 18, "end", italic=True)

# zoom guides
add(f'<path d="M80,{TY+TH} L80,430 M550,{TY+TH} L880,430" stroke="{PURPLE}" stroke-opacity="0.45" stroke-width="1.5" stroke-dasharray="5 6" fill="none"/>')
add(f'<path d="M1060,{TY+TH} L1000,430 M1580,{TY+TH} L2320,430" stroke="{BLUE}" stroke-opacity="0.45" stroke-width="1.5" stroke-dasharray="5 6" fill="none"/>')

# ---- Search region expanded ------------------------------------------------
X0, Y0, SW = 80, 440, 800
box(X0 - 12, Y0 - 12, SW + 24, 700, PURPLE, sw=1.5)

box(X0, Y0, SW, 108, BLUE, BLUE.strip("#"))
text(X0 + 14, Y0 + 28, "@0     FILE HEADER", BLUE, 19, weight="bold")
lines(X0 + 14, Y0 + 56, ['magic "TSV2" · version · camera · hour_start',
                         "codec (H.264) · SPS/PPS extradata ≤ 512 B"], WHITE, 17, 25)

y = Y0 + 122
box(X0, y, SW, 84, ORANGE, ORANGE.strip("#"))
text(X0 + 14, y + 28, "@568   SUMMARY", ORANGE, 19, weight="bold")
text(X0 + 14, y + 58, "n_chunks · n_events · kind_mask u64 · last_ts", WHITE, 17)

y += 98
box(X0, y, SW, 150, TEAL, TEAL.strip("#"))
text(X0 + 14, y + 28, "@1024  CHUNK DIR [64] × 24 B", TEAL, 19, weight="bold")
lines(X0 + 30, y + 60, ["0  15:00:00  @65536      -",
                        "1  15:01:00  @48,210,544  motion,person",
                        "2  15:02:00  @93,877,021  -"], WHITE, 17, 26)
text(X0 + 560, y + 60, "start_ts offset kind_mask", GREY, 15)
dir_row_y = y + 86

y += 164
EVY = y
box(X0, y, SW, 286, GREEN, GREEN.strip("#"))
text(X0 + 14, y + 28, "@4096  EVENT TABLE [1280] × 48 B", GREEN, 19, weight="bold")
text(X0 + 14, y + 56, f"{'id':<3}{'kind':<7}{'start → end':<20}{'flags':<10}play_from", GREY, 16)
rows = [("1", "motion", "15:01:14→15:01:31", "", "@48,876,102", WHITE),
        ("2", "person", "15:01:20→15:01:29", "", "@49,307,668", WHITE),
        ("3", "person", "15:59:50→16:00:00", "CONTINUES", "@1,7xx,…", WHITE),
        ("4", "motion", "15:58:02→ open", "OPEN", "@1,6xx,…", GREY)]
for i, (n, k, t, f, o, c) in enumerate(rows):
    yy = y + 84 + i * 28
    text(X0 + 14, yy, f"{n}  {k:<7}{t:<20}{f:<10}{o}", c, 16)
ev_row_y = y + 84 + 28 - 6
add(f'<line x1="{X0+10}" y1="{y+200}" x2="{X0+SW-10}" y2="{y+200}" stroke="{GREEN}" stroke-opacity="0.5" stroke-dasharray="4 5"/>')
text(X0 + SW / 2, y + 236, "zero-filled, pre-allocated", GREEN, 17, "middle", italic=True)
text(X0 + SW / 2, y + 262, "entries written & closed in place (pwrite)", GREEN, 17, "middle", italic=True)

text(X0, Y0 + 728, "One 64 KiB read answers: what happened this hour, and where it is.", PURPLE, 18, weight="bold")

# ---- Chunk expanded --------------------------------------------------------
CX, CY, CW = 1000, 440, 1320
box(CX - 12, CY - 12, CW + 24, 410, BLUE, sw=1.5)
box(CX, CY, 300, 150, TEAL, TEAL.strip("#"))
text(CX + 14, CY + 28, "CHUNK HEADER 64 B", TEAL, 19, weight="bold")
lines(CX + 14, CY + 58, ['magic "TSVC" · seq', "start_ts · end_ts", "n_records · n_keys", "data_len · crc32"], WHITE, 16, 22)
box(CX + 312, CY, 300, 150, ORANGE, ORANGE.strip("#"))
text(CX + 326, CY + 28, "KEY INDEX [128] × 16 B", ORANGE, 19, weight="bold")
lines(CX + 326, CY + 58, ["15:01:00.0  @48,212,656", "15:01:02.0  @48,960,211", "15:01:04.0  @49,307,668", "…   ts → offset"], WHITE, 16, 22)
text(CX + 640, CY + 30, "records: one access unit each, as received (no decode)", BLUE, 18, weight="bold")
RY = CY + 52
rx = CX + 640
recs = "KPPPPPKPPPPPKP"
rw = (CW - 650) / len(recs)
krec = []
for c in recs:
    if c == "K":
        box(rx, RY, rw - 6, 98, ORANGE, ORANGE.strip("#"), sw=2)
        text(rx + (rw - 6) / 2, RY + 56, "K", ORANGE, 20, "middle", "bold")
        krec.append(rx + (rw - 6) / 2)
    else:
        box(rx, RY + 22, rw - 6, 54, BLUE, None, sw=1.5)
        text(rx + (rw - 6) / 2, RY + 56, "P", BLUE, 16, "middle")
    rx += rw
for kx in krec:
    arrow(f"M{CX+612},{CY+80} C{CX+625},{CY+180} {kx},{CY+200} {kx},{RY+102}", ORANGE, 1.8, dash=True)

text(CX + 14, CY + 214, "record =", WHITE, 18, weight="bold")
fields = [("len u32", BLUE), ("stream u8", BLUE), ("flags u8 (KEY|AUDIO)", ORANGE), ("rsv u16", GREY),
          ("ts i64", TEAL), ("payload: Annex-B access unit", WHITE), ("crc32c", GREEN)]
fx = CX + 120
for f, c in fields:
    w = 14 + len(f) * 10.8
    box(fx, CY + 192, w, 34, c, None, sw=1.8)
    text(fx + w / 2, CY + 215, f, c, 16, "middle")
    fx += w + 6
lines(CX + 14, CY + 262, ["• a chunk always starts on a keyframe (≈ 1 min) → every chunk decodes on its own",
                          "• keyframes carry SPS/PPS, so export = copy bytes from a K onwards (no re-encode)",
                          "• chunk header + key index are written when the chunk closes; until then a reader",
                          "  rebuilds them by CRC-scanning the records (also how crash recovery works)"], WHITE, 17, 26)

# ---- Arrows from the search region into the chunk --------------------------
arrow(f"M{X0+SW-10},{dir_row_y} C{X0+SW+120},{dir_row_y} {CX-120},{CY+40} {CX-4},{CY+40}", TEAL, 2.5)
text(X0 + SW + 52, CY + 24, "offset", TEAL, 17)
ky = krec[2]
GAPY = 862
arrow(f"M{X0+SW-10},{ev_row_y} C{X0+SW+70},{ev_row_y} {X0+SW+60},{GAPY} {X0+SW+130},{GAPY} "
      f"L{ky-60},{GAPY} C{ky},{GAPY} {ky},{GAPY-20} {ky},{RY+102}", PURPLE, 3)
text(X0 + SW + 150, GAPY + 34, "play_from (preroll_key_off): event → byte offset in the same file · no DB, no second lookup",
     PURPLE, 18, weight="bold")

# ---- Query paths -----------------------------------------------------------
QX, QY = 1000, 940
box(QX - 12, QY - 12, CW + 24, 360, SALMON, sw=1.5)
text(QX + 6, QY + 22, "QUERIES", SALMON, 22, weight="bold")
qs = [
    ('"any pedestrians today?"', "tsvctl query -kind pedestrian -today",
     "24 files × 64 KiB → summary.kind_mask skips quiet hours → event table → list of clips with offsets"),
    ('"show me 15:42:10"', "tsvctl at -cam cam1 15:42:10",
     "path from time → chunk dir (minute) → key index (GOP) → offset: 2 reads, ~2 ms"),
    ('"play / export clip 3"', "tsvctl export -kind person -today -clip 3 -o clip.mp4",
     "read records from play_from until ts > end_ts, across hour files (CONTINUES)"),
]
for i, (q, cmd, how) in enumerate(qs):
    yy = QY + 66 + i * 96
    text(QX + 6, yy, q, WHITE, 19, weight="bold")
    text(QX + 360, yy, cmd, TEAL, 17)
    text(QX + 26, yy + 30, how, GREY, 17)

# ---- Notes -----------------------------------------------------------------
NY = 1220
text(80, NY, "durability", GREEN, 19, weight="bold")
lines(80, NY + 30, ["write order: record bytes → chunk header/key index → chunk dir & summary",
                    "torn tail after power loss: CRC scan finds the last good record, truncates,",
                    "open events are closed at that timestamp"], GREEN, 16, 24)
text(80, NY + 128, "retention", GREEN, 19, weight="bold")
lines(80, NY + 158, ["delete the oldest hour file. nothing is ever rewritten.",
                     "events spanning an hour: CONTINUES in this file, CONTINUED_FROM in the next"], GREEN, 16, 24)
text(QX + 6, NY + 140, "events come live from the camera's detector (Reolink GetMdState / GetAiState),",
     GREY, 16, italic=True)
text(QX + 6, NY + 164, "or later via tsvctl annotate into the zeroed slots, under a flock shared with tsvd;",
     GREY, 16, italic=True)
text(QX + 6, NY + 188, "the main stream is stored untouched.", GREY, 16, italic=True)

add("</svg>")
path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "tsv-v2.svg")
with open(path, "w") as f:
    f.write("\n".join(out))
print(path)
