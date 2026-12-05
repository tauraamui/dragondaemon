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
| `cmd/tsvctl` | `query`, `at`, `export`, `inspect` |

No cgo, no third-party modules.

## Usage

```sh
go build -o bin/ ./cmd/...

# record (credentials from ~/.config/cctv/cam1.env: CAM1_HOST/USER/PASS)
bin/tsvd -root /srv/cctv -cam cam1 -retain 72h

export TSV_ROOT=/srv/cctv
bin/tsvctl query -kind pedestrian -today          # list clips
bin/tsvctl query -kind motion,vehicle -last 6h -json
bin/tsvctl at -cam cam1 15:42:10                   # keyframe + byte offset
bin/tsvctl export -today -clip 3 -o clip.mp4       # remux, no re-encode (ffmpeg)
bin/tsvctl export -cam cam1 -from 15:40 -to 15:45 -o range.mp4
bin/tsvctl export -kind motion -today -clips all -o motion.mp4   # every clip back to back, one chapter each
bin/tsvctl export -kind motion -from 18:00 -to 20:00 -clips 2,5-7 -merge 10s -o evening.mp4
bin/tsvctl inspect $TSV_ROOT/cam1/2026-12-05/15.tsv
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

## Not done yet

- **Late event insertion** (`tsvctl annotate` / an offline detector) into
  already-closed hour files. The format supports it; the tool doesn't exist
  yet, and inserting into the hour tsvd is still writing needs a file lock so
  the live writer's in-memory summary doesn't overwrite the new entries.
- H.265 depacketising; audio track (AAC is ignored).
- Own MP4 muxer (export writes Annex-B and remuxes with ffmpeg; each reel gets its own averaged frame rate, since the camera drops to ~12 fps at night).
- Detection from the sub stream (needs a decoder); today events come from the camera.
- Multi-camera daemon config; a cross-file event cache for very long ranges.
