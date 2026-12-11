# TSV v2: Time Series Video (prototype)

A recording format and tooling where **events and video live in the same file**.
An event record holds the byte offset of its footage, so a search returns
*where* the video is, not just *when* — no database, no second lookup.

![TSV v2 file structure](docs/tsv-v2.png)

![Querying and exporting a day of footage](docs/tsv-demo.gif)

*Querying and exporting real footage from one camera's store (recorded with
[VHS](https://github.com/charmbracelet/vhs) from [`docs/demo.tape`](docs/demo.tape)).
Queries read only each hour's 64 KiB search region; exports copy the stored
H.264 without re-encoding.*

### One export, many events

The clip below is **one file written by one command**. Every jump in it, from
one event to the next and across hours of footage, is a cut made by
`tsvctl export` itself, not an edit:

```
$ tsvctl export -today -kind vehicle -clips 2,4,6,14,25,28 -o vehicles.mp4
CHAPTER  AT       FOOTAGE              LENGTH  EVENTS
1        0:00:00  16:00:16 → 16:00:36  20s     vehicle 16:00:20 (16s)
2        0:00:20  16:13:15 → 16:13:21  7s      vehicle 16:13:18 (3s)
3        0:00:27  16:15:41 → 16:16:01  20s     vehicle 16:15:45 (16s)
4        0:00:47  17:35:05 → 17:35:13  7s      vehicle 17:35:09 (4s)
5        0:00:54  19:45:06 → 19:45:15  9s      vehicle 19:45:11 (4s)
6        0:01:03  21:14:40 → 21:15:01  21s     vehicle 21:14:44 (17s)
wrote vehicles.mp4: 6 chapter(s), 1858 frames, 0:01:24 of footage
```

[![The vehicles.mp4 export: six vehicle events from one afternoon and evening, played back to back](docs/export-demo.avif)](docs/export-demo.mp4)

*How to read it: it opens on the command and its output, then plays the six
events back to back. The bar under the picture is the day from 16:00 to 21:20,
with the six events marked in green; the yellow playhead jumps over the hours the
export left out, and a banner names each gap ("export skipped 1h 19m 4s"). The
export itself is the camera's original 2560×1920 H.264, copied without
re-encoding; this web copy is scaled to 640×480, has the caption bar and opening
card added, and has number plates blurred. The cuts, their order and their timing
are exactly as exported. [MP4 with chapter markers](docs/export-demo.mp4).*

Supersedes the original raw-pixel design in [`docs/tsv-v1.md`](docs/tsv-v1.md):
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
| `cmd/tsvctl` | `query`, `at`, `export`, `live`, `serve`, `inspect`, `annotate`, `rm`, `search` |
| `tsv/fmp4` | MP4 from H.264 access units, timed from the recorded timestamps, no re-encode: fragmented for streaming, or a regular file with the index first for downloads |
| `tsv/web` | HTTP API and page behind `tsvctl serve`: a day's coverage and events, keyframe lookup, fMP4 video from any instant, and live video followed from the file being recorded; MP4 downloads (index first, exact length, no ffmpeg) and event thumbnails (ffmpeg, cached); the page has day and hour timelines, kind filters, an event list with thumbnails and downloads, and a live view; hiding and restoring events and bookmarks with notes, each logged with the Tailscale login that made it; installable as a phone app (PWA); search by description; zones drawn on the picture, to search within |
| `tsv/detect` | YOLOX output decoding, NMS, a frame-to-frame tracker and the rules that turn tracks into events (pure Go) |
| `cmd/tsvdetect` | offline detector: decodes stored motion events (ffmpeg, VAAPI), runs YOLOX-s via ONNX Runtime, annotates people, vehicles and animals, and embeds crops of them for search |
| `tsv/detect/yolox` | the YOLOX model through ONNX Runtime (cgo), shared by `tsvdetect` and `tsvctl export -redact` |
| `tsv/redact` | hides people (or other kinds) and whole zones in a copy of the footage: detection at 10 fps, pixelation, re-encode (ffmpeg) |
| `tsv/search` | the search sidecars (`<HH>.vec` beside each hour file: vector + JPEG crop per record, append-only, CRC'd) and ranking (pure Go) |
| `tsv/clip` | MobileCLIP-S2 image and text models via ONNX Runtime, CLIP's BPE tokenizer, crop preparation |
| `tsv/night` | when a camera was in night vision, and whether anything moved in its night-only zones, read from its footage (`<root>/<camera>/night.json`) |
| `tsv/zone` | named areas of a camera's picture (`<root>/<camera>/zones.json`), with a set for each view the camera has had; polygon tests (pure Go) |

The format and recorder use no cgo and no third-party modules. `tsvdetect`
and `tsvctl` use `github.com/yalue/onnxruntime_go` (pinned to v1.37.0, the
release matching Arch's `onnxruntime-cpu` 1.29), which needs cgo; `tsvctl`
only loads ONNX Runtime on the first search. ffmpeg is needed at run time
for detection, exports and thumbnails.

## Usage

```sh
go install git.catkin.dev/tauraamui/tsv/cmd/...@latest   # or, in a checkout:
go build -o bin/ ./cmd/...

# record (credentials from ~/.config/cctv/cam1.env: CAM1_HOST/USER/PASS)
bin/tsvd -root /srv/cctv -cam cam1 -retain 72h
# tsvd reboots the camera when it is sick for 8 of the last 10 minutes: the
# stream stalls for over a second 3+ times a minute, brings under a frame a
# second, or the camera's API stops answering. Night mode (12 fps, steady)
# is not sick. After a reboot it waits 30 min before another, doubling up to
# 6 h while it stays sick. -watchdog=false turns it off;
# -watchdog-need / -watchdog-window tune it.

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
# for sharing: pixelate people wherever they are, and whole zones (re-encodes; see "Redacted exports")
bin/tsvctl export -today -kind vehicle -clips 3 -redact person -redact-zone "main road" -o share.mp4
bin/tsvctl live                                    # live picture in a window (mpv), zones drawn over it (z hides them)
bin/tsvctl live -via "" -stream sub -player ffplay # straight from the camera: lighter stream / other player
# web front end on http://127.0.0.1:8484 (no login: reach it via tailscale serve or ssh -L)
bin/tsvctl serve                                   # -addr 127.0.0.1:8484; -writers a@x,b@y limits who may hide and bookmark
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

## Redacted exports

Footage that shows people beyond your own property is personal data, and
posting it unedited is hard to justify. `tsvctl export -redact person`
pixelates every person in the export, and `-redact-zone "main road"`
pixelates a zone (drawn in the web page) in every frame, for a road or a
neighbour's house. Both can be given; `-redact` also takes `vehicle` and
`animal`. The stored footage is never changed: the export is decoded and
encoded again (x264, `-crf 20`, `-preset veryfast`), so it is slower (about
real time for 2560×1920 on the Ryzen 5 7640HS) and somewhat smaller.

People are found the way tsvdetect finds them, with YOLOX-s, but tuned to
hide too much rather than too little: every frame within 100 ms is looked
at (`-redact-every`), the threshold is 0.2 (`-redact-conf`), every box is
grown by 15% on each side (`-redact-pad`) and kept hidden for 0.5 s before
and after it was seen (`-redact-hold`), so a person missed for a few frames
stays covered. A box is pixelated in blocks a quarter of its shorter side,
so a head comes out a block or two across.

The web page does the same from the **Clip** panel: tick **People**,
**Vehicles** or any of the camera's zones under "Hide in the download", and
the server finds and follows each person through the clip (a progress bar
shows how far it has got; it runs one job at a time, about real time).
From then on the picture shows what the download will hide, pixelated in
the same blocks, with a red box round each person found and a chip for each
under the panel. Click a box or its chip to leave that person in (the box
turns green and dashed: yourself, say), and again to hide them. Moving the
clip's ends finds everyone again, and whoever was left in stays left in.
**Download redacted MP4** then makes the file on the server and downloads
it; redacted downloads are at most 10 minutes. A zone hides everything in
it, a person left in included. `tsvctl serve` loads the detector
(`-model`) on the first redaction; without it, only zones can be hidden.

It is not a guarantee. The detector sees a 640-pixel-wide copy of the
picture, so someone far away and small can be missed, as can someone mostly
hidden behind a car or a hedge, and there is no number plate detector:
hide the road with a zone, or check plates by hand. Watch a redacted export
through before posting it.

## Running as a service

`deploy/tsvd@.service` is a systemd user unit, one instance per camera
(`tsvd@cam1` reads `~/.config/cctv/cam1.env`). It records to `/srv/cctv/tsv`
and waits for that mount instead of writing to the root filesystem.
`deploy/setup-cctv-mount.sh` is the one-off setup: fstab entry by label,
a udev rule against USB autosuspend, and enabling the unit.

`deploy/tsvweb.service` keeps `tsvctl serve` running on localhost:8484.
Phones reach it over the tailnet with
`tailscale serve --bg --https=443 http://127.0.0.1:8484` (HTTPS certificates
must be turned on for the tailnet). Open the `https://<host>.<tailnet>.ts.net`
address and use "Add to Home screen" or "Install app" to get it as an app.

On the page, **Clip** marks a stretch to download: it starts as the event
being watched (or the minute around the playhead), shown as red handles on
the timelines. Drag them, nudge them by a second, or set them to the
playhead; the hour strip zooms to the clip while it is open, and the
picture shows the frame where it cuts. Preview plays just the clip; a
download is at most an hour. Keys: Space play/pause, ←/→ 10 s (Shift:
1 min), `[` `]` previous/next event, C clip (I/O: start/end at the
playhead), M bookmark, Esc closes a panel. On a wide screen the page fits
the window: the event list and search results scroll on their own, and
dragging the list's left edge (or ←/→ on it) resizes it; double-click
puts it back.

**Storage** (beside Footage in the header, or `#storage`) shows the store's
disk: what each camera keeps, what else is on it, what is free and the
space tsvd always leaves free (`-min-free-gb`); how many days are kept,
the recording rate over the last 24 hours, whether the retention period
(`-retain`) fits on the disk at that rate, and when the next hour goes.
Below it, every hour on disk as a grid, coloured by size, with gaps (bar
height is how much of the hour was recorded), the hours due to go within a
day, and the hours tsvd removed and why. tsvd writes its policy and
removals to `<root>/<cam>/storage.json` (see `tsv.Retention`) at each
5-minute check.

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

## Search by description

With a MobileCLIP-S2 model installed, `tsvdetect` also crops the best three
frames of every object it keeps (confident, large, not cut by the frame
edge, spread over the track), cut tight to the object from the
full-resolution frame and padded square with grey,
and stores each crop's 512-number embedding with a small JPEG in a sidecar
beside the hour file (`2026-12-06/12.vec`; retention deletes it with the
footage). A description goes through the same model's text side, prefixed
"a photo of", and the closest crops win, one per event. Nothing is
labelled in advance, so any wording works: "person wearing a pink top",
"white van", "someone with a dog". It is a ranking, not a yes/no; colours
mean nothing on night (infrared) footage, and distant people match less
well. On the Ryzen 5 7640HS a crop costs about 100 ms on two threads.

```sh
# model: Xenova/mobileclip_s2 on Hugging Face (Apple sample-code licence):
#   onnx/vision_model.onnx, onnx/text_model.onnx, tokenizer.json
#   into ~/.local/share/tsvdetect/mobileclip_s2/
tsvctl search -last 7d -n 10 -out /tmp/hits "person wearing a pink top"
tsvctl search -zone drive "person carrying a parcel"
```

### Zones

A zone is a named polygon on a camera's picture ("drive", "path"), drawn
in the web page with **✎ Edit zones** (New zone, drag a box, then drag
its corners into shape; a hollow dot on an edge adds a corner, a
double-click on a corner removes it) and shown over the video with
**▱ Zones**. They are kept per camera in `<root>/<camera>/zones.json` as
fractions of the frame, so they fit both streams, and every save is in
the audit log with who made it.

Search can keep to a zone (the "Anywhere" menu, `zone=` in the API,
`tsvctl search -zone`), judged on where each object **stood**: the bottom
centre of its box, so a person on the pavement whose head overlaps the
drive in the picture is not on the drive. With the object's path (version
4) the whole of it counts, and the menu beside the zone says how:

- **was in** (`how=in`): stood in it at least once;
- **came into** (`enter`): seen outside it, then in it;
- **crossed** (`cross`): came in and went out again, covering at least half
  the zone in the direction travelled (coming onto the drive and going back
  the same way, or clipping a corner, is not crossing); appearing or
  vanishing at the edge of the picture counts as coming or going;
- **stayed 10 s+ in** (`stay`, `stay=` seconds): in it that long altogether.

Footage analysed before paths has only its three crops: "was in" uses
them, the others leave it out and say how many sightings they could not
check. Zones are applied when searching, never when detecting, so a new or
redrawn zone covers everything already indexed.

When the camera is moved, its old zones no longer fit the new view, but
they still fit everything recorded before. Redraw them with **The camera
moved** ticked in the editor: the new zones start at the time on screen,
and footage from before keeps the zones drawn for it, for searches, the
ignore check, paths and the zones drawn over the video. The page plays on
across the change, swapping zones as it goes. Saving without the tick
changes the zones of the footage on screen, for the whole stretch they
cover; **Use the earlier zones here** drops a set (Undo puts it back).
The file keeps the current zones at the top, which is all the live
overlays read, and the earlier sets after them (`"earlier": [{"from": ms,
"zones": [...]}]`); `GET /api/zones` gives every set as `sets`, and
`POST /api/zones` takes `from` to start a set, `set` to change one and
`merge` to drop one.

```sh
tsvctl search -zone "front drive" -how cross "person walking"
tsvctl search -zone "front door" -how stay -stay 30s "person"
```

A zone can be marked **ignore** ("Ignore what stays in here" in the
editor), for an area whose comings and goings are noise, like the road
outside. An object that spent at least 75% of its path in ignore zones and
never set foot in another zone is left out of the event list, the timeline
and searches; a motion event is left out when every object seen during it
was. The day's count says how many, and **Show ignored** brings them back
(`ignored=1` in the API). Nothing is removed, and a search that names the
zone ("car crossing the road") still finds them.

The camera's motion events that tsvdetect has examined and found no
person, vehicle or animal in (insects or snow lit by the camera's
infrared, rain, shadows) are left out the same way: the day's count says
how many had nothing found, and **Show nothing found** brings them back,
badged. Motion not yet examined stays in the list until tsvdetect gets to
it (about a minute after it ends). They cost nothing to keep: the footage
is recorded either way, and the detector has already looked.

The camera's own motion detection is kept out of ignore zones too, since
TSV cannot tell where in the picture a motion event was (only the objects
the detector followed have a position): flickering lights in a window
would otherwise hold a motion event open all evening. tsvd turns off
every cell of the camera's motion grid (80 × 60 on cam1) that an ignore
zone covers any of, within 15 s of the zones being saved, and turns them
back on when the zone goes or stops being an ignore zone. What the camera
watched before, and any change made in the camera's own app since, is
kept in `<root>/<camera>/motion-area.json`, so only TSV's own masks come
and go; the camera is checked every 10 minutes in case it was reset.
`tsvd -mask-ignore=false` leaves the camera's motion area alone.

An ignore zone can be **only at night** (the box beside "Ignore what
stays in here"): Christmas lights in a window, or their reflection on a
wet road, are only noise in the dark. Night means the camera was in night
vision, its black-and-white infrared picture: the camera's API does not
say when it switches, so tsvd reads it from the footage, where the
picture then has no colour at all (on cam1 the spread of the colour
planes is never above 0.5 at night and never below 6 by day). It goes
back over the footage kept, a frame every 10 minutes with each switch
narrowed down to 30 s (about 4 minutes of one core, once), then looks at
a frame a minute as it records, and keeps the log in
`<root>/<camera>/night.json` (needs ffmpeg). A night-only zone applies to
the event list, searches and paths only for what was seen in the dark,
by the log; by day it is as if it were not there. The camera's motion
area masks it when night vision comes on and gives it back when it goes
off. The page draws night-only zones only over footage from the dark, and
the timelines show night vision as a band along the top
(`"night"` in `/api/day`). On cam1 night vision came on at 16:11–16:16
and went off at 07:36 in early December.

A night-only zone also stands down once nothing moves in it: the lights
go off at bedtime, and from then on the zone is as if it were not there,
so the camera reports motion there again and what is seen there is no
longer left out. At night tsvd samples the footage a minute at a time
for it: the keyframes of the last 6 s at 160×120, and how much the
zone's pixels change from one keyframe to the next (mean absolute
difference, grey levels). On cam1 lights that fade and twinkle are never
under 6 and their reflection on the road never under 1.3, while with
them off both sit at 0.3–0.5; 1 and above counts as moving. A zone
starts each night in force and changes only after 3 samples in a row
agree, so a car going by or a minute in which the lights happen to hold
still changes nothing; the change is dated from the first of the three.
(So the camera's motion area gives the zone back about 3 minutes after
the lights go off, and masks it again about 3 minutes after they come
back on.) It is kept in `night.json` beside the night spans (`"zones"`),
read back over the nights kept the first time (about a quarter of a
second a sample, an hour or so for 12 days, a little each minute), and
`/api/day` gives it as `"still"` (by lower-case zone name) and
`"stillNow"`; the page draws a zone that stood down faded, labelled
"(ignoring off: nothing moving)". Marking
the road an ignore zone would also stop the camera reporting motion
there; the detector still sees what moves on it. On cam1 with the road
marked, about half the vehicle events (124 of 241 over 5–8 Dec) and a tenth
of the motion events drop out.

**〰 Paths** draws how each object the detector followed moved, over the
video as it plays: solid where it has been, dotted where it goes next,
a dot on its feet. The object behind a search result, and those of the
detector event being played, are drawn bold even with Paths off, from a
few seconds before they appear. The page gets them from
`/api/paths?cam=&from=&to=`.

The zone and the rule can also be written into the description: "person
walking across my drive" searches people that crossed *front drive* for
"person walking". A zone is named in full or by the end of its name if
that is unambiguous ("drive", "door"), and the word before it says how:
across, through, over or crossing for crossed; into, onto, entering or
arriving for came into; on, in or at for was in, or stayed after a verb
like parked, waiting, standing or loitering ("van parked on the road").
A single kind of object in the words ("man", "van", "dog") becomes the
kind filter. The menus and flags win over the words; the page says how it
read the search, with a link to search the words as typed (`parse=0`,
`tsvctl search -as-typed`).

Detector version 4 means "events, search crops and paths": each kept
object's path (where it stood in every analysed frame) goes in the same
sidecar, for zones. Version 3 had no paths, version 2 cut square crops
around the object, mostly background. Footage analysed by an older version
gets only what it lacks: from 3 the paths, from 1 or 2 crops and paths (no
events are written again: re-detecting a backlog merges events into longer
reels and would leave near-duplicates). New motion events always come
first; with `-follow`, a pass spends at most two minutes on older footage,
newest first, so a backlog never delays new events. It reaches back as
far as `-since`: run `tsvdetect -since 288h` once (with the service
stopped) to give all 12 days paths, or let the service do the last 24 h.
The web page shows a search box when `tsvctl serve` finds the model; the
text model (about 250 MB) loads on the first search. It lists the 40 best
matches newest first, each with its rank ("match #3"); **Best match**
lists them in rank order instead (the choice is remembered).

## Not done yet

- Removed events still set their kind bit in the summary and chunk masks.
  The masks are only hints for skipping files, so queries stay correct, but
  such a file is read instead of skipped.
- H.265 depacketising; audio track (AAC is ignored).
- Own MP4 muxer (export writes Annex-B and remuxes with ffmpeg; each reel gets its own averaged frame rate, since the camera drops to ~12 fps at night).
- Live detection from the sub stream; today live events come from the camera, detected ones a few seconds after the motion ends.
- Search: a whole-frame embedding per event for scene queries ("van parked on the drive"); captions from a small vision-language model.
- Use the XDNA NPU or the iGPU for inference (CPU today, ~70 ms a frame with 4 threads).
- Multi-camera daemon config; a cross-file event cache for very long ranges.
