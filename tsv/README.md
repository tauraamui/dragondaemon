# TSV v2: Time Series Video (prototype)

A recording format and tooling where **events and video live in the same file**.
An event record holds the byte offset of its footage, so a search returns
*where* the video is, not just *when* — no database, no second lookup.

![TSV v2 file structure](docs/tsv-v2.png)

Supersedes the raw-pixel layout in [`../time-series-video.md`](../time-series-video.md):
frames are stored as the camera's own H.264 access units (≈550× smaller than
raw pixels), and events reference timestamps and byte offsets instead of frame numbers.

## Principle: store now, annotate later

Footage is written **as received, immediately**: no decoding, no detection
in the recording path. Events are metadata that can be added at any time
afterwards, live from a camera's detector, or later by a slower offline
detector working through the archive. That is what the zero-filled,
pre-allocated event table and kind masks are for: inserting an event into
an already-recorded hour is an in-place write into the search region, never
a rewrite of the video.

`tsvctl annotate` (and `Store.Annotate` for a detector written in Go) does
that insertion, into closed hours and into the hour tsvd is still writing.
The two writers share the search region safely: each takes an exclusive
`flock` on the hour file around every update of the summary, chunk directory
and event table, and re-reads what the other may have added first. Frame
records are append-only and only ever written by tsvd, so they take no lock.
An annotation that spans an hour is split with the same CONTINUES /
CONTINUED_FROM links the recorder writes; queries merge it back into one
clip, and show who wrote each event (`BY`: live or annotated).

## Layout

- One file per camera per hour: `<root>/<camera>/<YYYY-MM-DD>/<HH>.tsv` (UTC).
- **Search region** (first 64 KiB): header + SPS/PPS, summary with an event
  kind bitmask, a 64-slot chunk directory, and a 1280-entry event table.
  Zero-filled up front and updated in place.
- **Chunks** (~1 min, always starting on a keyframe): 64 B header + 128-entry
  key index, then records `len | stream | flags | ts | payload | crc32c`.

See `format.go` for exact offsets.

## Packages and commands

| Path | What |
|---|---|
| `tsv` | format, `Writer` (with crash recovery), reader, `Store` queries, hourly `Recorder` |
| `tsv/rtsp` | dependency-free RTSP client: Digest/Basic auth, TCP-interleaved RTP, H.264 FU-A/STAP-A depacketiser |
| `tsv/reolink` | polls the camera's own motion/AI detectors (`GetMdState`, `GetAiState`) for events |
| `cmd/tsvd` | recorder daemon: RTSP → TSV, detector events, retention |
| `cmd/tsvctl` | `query`, `at`, `export`, `live`, `inspect`, `annotate`, `rm` |
| `tsv/detect` | YOLOX output decoding, NMS, a frame-to-frame tracker and the rules that turn tracks into events (pure Go) |
| `cmd/tsvdetect` | offline detector: decodes stored motion events (ffmpeg, VAAPI), runs YOLOX-s via ONNX Runtime, annotates people, vehicles and animals |

The format, recorder and `tsvctl` use no cgo and no third-party modules.
Only `tsvdetect` does: `github.com/yalue/onnxruntime_go` (pinned to v1.37.0,
the release matching Arch's `onnxruntime-cpu` 1.29) and ffmpeg at run time.

## Usage

```sh
go build -o bin/ ./cmd/...

# record (credentials from ~/.config/cctv/cam1.env: CAM1_HOST/USER/PASS)
bin/tsvd -root /srv/cctv -cam cam1 -retain 72h

export TSV_ROOT=/srv/cctv
bin/tsvctl query -kind pedestrian -today          # list clips
bin/tsvctl query -kind motion,vehicle -last 6h -json
bin/tsvctl at -cam cam1 15:42:10                   # keyframe + byte offset
# export: without -kind, every frame in the window; with -kind, only the
# matching events, back to back, one chapter each (gaps left out)
bin/tsvctl export -from 15:40 -to 15:45 -o range.mp4      # -cam needed only with several cameras
bin/tsvctl export -today -kind person -o people.mp4
bin/tsvctl export -from 18:00 -to 21:00 -kind vehicle -merge 10s -o cars.mp4
bin/tsvctl export -kind motion -today -clips 2,5-7 -o some.mp4   # pick by number from tsvctl query
bin/tsvctl live                                    # live picture in a window (mpv), e.g. while cleaning the lens
bin/tsvctl live -stream sub -player ffplay         # lighter stream / other player
bin/tsvctl inspect $TSV_ROOT/cam1/2026-12-05/15.tsv

# add events to footage already on disk
bin/tsvctl annotate -kind person -from 17:51:20 -to 17:51:35        # -conf 0.8 -preroll 5s
bin/tsvctl annotate -kind vehicle -at 2026-12-04T09:12:00 -for 20s
detector | bin/tsvctl annotate -f -     # JSON lines, re-running is a no-op:
#   {"camera":"cam1","kind":"person","start":"2026-12-05T17:51:20Z","end":"2026-12-05T17:51:35Z","confidence":0.82}

# hide events (a tombstone flag; nothing is erased)
bin/tsvctl rm -kind person -today -clips 2           # dry run
bin/tsvctl rm -kind person -today -clips 2 -yes
bin/tsvctl rm -today -restore -clips all -yes        # undo
```

## Running as a service

`deploy/tsvd@.service` is a systemd user unit, one instance per camera
(`tsvd@cam1` reads `~/.config/cctv/cam1.env`). It records to `/srv/cctv/tsv`
and waits for that mount instead of writing to the root filesystem.
`deploy/setup-cctv-mount.sh` is the one-off setup: fstab entry by label,
a udev rule against USB autosuspend, and enabling the unit.

```sh
journalctl --user -u tsvd@cam1 -f
systemctl --user restart tsvd@cam1   # after go install ./cmd/...
```

## Offline detection

`tsvdetect` works through motion events that have closed, analyses each
stretch of footage once at 5 fps, and annotates what it finds. It records
the detector version in each motion event's `Analysed` field, so it never
repeats work, and `-reanalyse` redoes it after a model or rule change. A
detection becomes an event only as a track (an object followed over frames):

- at least 3 sightings, best score 0.5 (`-min-score`);
- vehicles must move 4% of the frame diagonal, so parked cars are ignored;
- a vehicle seen 10+ times that travels 8% needs only 0.4 (a car turning or
  half hidden behind another rarely scores high);
- tracks of one kind within 3 s merge into one event; it ends 1 s after the
  last sighting and plays from a keyframe 3 s before the first.

```sh
# model: YOLOX-s ONNX (Apache-2.0) from the Megvii YOLOX releases
tsvdetect -root /srv/cctv/tsv -since 6h -dry-run -v   # every track and why it was kept or dropped
tsvdetect -root /srv/cctv/tsv -since 24h              # annotate for real
```

`deploy/tsvdetect@.service` runs it with `-follow` (a pass every 30 s) at low
priority: nice 15, idle I/O, at most two cores. A reel that fails three times
is skipped until the next restart; on SIGTERM it finishes the current reel.

## Not done yet

- Removed events still set their kind bit in the summary and chunk masks.
  The masks are only hints for skipping files, so queries stay correct, but
  such a file is read instead of skipped.
- H.265 depacketising; audio track (AAC is ignored).
- Own MP4 muxer (export writes Annex-B and remuxes with ffmpeg; each reel gets its own averaged frame rate, since the camera drops to ~12 fps at night).
- Live detection from the sub stream; today live events come from the camera, detected ones a few seconds after the motion ends.
- Use the XDNA NPU or the iGPU for inference (CPU today, ~70 ms a frame with 4 threads).
- Multi-camera daemon config; a cross-file event cache for very long ranges.
