# Omarchy desktop: the live picture on the TV

The desktop side of watching cam1, for an Omarchy (Hyprland) machine with a
TV attached. Everything plays tsvweb's `/live` (`tsvctl serve` on
127.0.0.1:8484), so nothing here needs the camera's password.

| File | Goes to | What it does |
|---|---|---|
| `live-cctv` | `~/.local/bin/live-cctv` | Runs `tsvctl live` (mpv, zones drawn) and puts it full screen on the TV when one is connected; focuses it if it is already open. |
| `live-cctv.desktop` | `~/.local/share/applications/` | "LIVE CCTV" in the app launcher. |
| `CctvFeed.qml` | `~/.config/omarchy/lock-designs/` | lock-explorer design `my-cctvfeed`: the live feed with the camera's zones over it (from `/api/zones`, re-read every 30 s) and a clock. |
| `lock-explorer-cctv-tv.patch` | the lock-explorer plugin | Shows `my-cctvfeed` on the TV (EDID model "UMC SHARP") while locked, and leaves the TV lit when the other displays blank. |

The patch is against lock-explorer v2.0.16's `Service.qml`. A plugin
update overwrites it; apply it again with

```sh
git -C ~/.config/omarchy/plugins/io.github.sirjul1337.lock-explorer apply \
  ~/src/tsv/deploy/omarchy/lock-explorer-cctv-tv.patch
```

and restart the shell. Change `cctvTvModel` in the patch (and `TV_DESC` in
`live-cctv`) for another TV.
