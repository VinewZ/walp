# walp

Display an image or video as a wallpaper on every Wayland output,
using the `wlr-layer-shell` protocol (background layer).

The image is scaled to *fill* each output: it covers the whole screen
without distortion, centre-cropping any overflow. Videos loop forever
and are likewise cover-cropped by the decoder. One surface is
created per output and follows output hotplug and scale changes.

![walp video wallpaper on Hyprland](screenshot.jpg)

*A looping video wallpaper on Hyprland (1920×1080).*

![walp colored ASCII video wallpaper](screenshot-ascii.jpg)

*The same clip in colored ASCII mode (`WALP_ASCII=300`).*

## Usage

```sh
walp <image-or-video>
```

`<image-or-video>` is the path to a PNG/JPEG image or a video file
(mp4, mkv, webm, mov, …) — the only argument. `walp` keeps running
until terminated (`SIGINT`/`SIGTERM`); to change the wallpaper, stop
it and start it again with the new media.

## Build

Pure Go, no cgo required:

```sh
CGO_ENABLED=0 go build -o walp ./cmd/walp
```

Or with [go-task](https://taskfile.dev):

```sh
task build                               # build into out/walp
task run -- $HOME/Pictures/wall.jpg      # build and run
task test                                # run tests
```

## Examples

Hyprland (`~/.config/hypr/hyprland.conf`):

```conf
exec-once = walp ~/Pictures/wallpaper.jpg
```

Stopping/restarting from a shell:

```sh
pkill walp
walp ~/Pictures/wallpaper.png &
```

## Notes

- Requires a compositor implementing `zwlr_layer_shell_v1`
  (Hyprland, sway, and other wlroots-based compositors).
- PNG and JPEG decoding uses the standard library only.
- The decoded image is not retained between paints (it is re-decoded
  on resize/scale changes), so steady-state memory stays close to
  the per-output framebuffers plus the Go runtime baseline.
- Videos are decoded by the **system ffmpeg** (`ffmpeg` and `ffprobe`
  must be in `PATH`; nothing is bundled). Playback loops forever at
  the source frame rate capped at 30 fps, cover-cropped to the
  largest output; smaller outputs are downscaled from the shared
  decoded frame. No audio is played.
- When every output is covered by a fullscreen or maximized window,
  video playback **pauses** (like Wallpaper Engine's *Pause*
  performance option): the decoder stops consuming frames, CPU use
  drops to ~0, and retained frame buffers are released. Detection
  uses `zwlr_foreign_toplevel_management_v1` when available, with a
  frame-callback-silence fallback. Set `WALP_DEBUG=1` to log
  pause/resume transitions.
- Video memory is dominated by ffmpeg itself (~100–160 MB RSS for
  1080p output, depending on the build); walp's own footprint stays
  close to the still-image path plus three pooled buffers per output.
- Set `WALP_ASCII=<cols>` (e.g. `WALP_ASCII=160`, or `1` for 160) to
  render the image or video as **colored ASCII art**: each cell's
  character comes from its luminance, the glyph is drawn in the
  cell's average color (luminance-boosted so dark colors stay
  visible) over a darkened average-color background. Works for
  stills and video. Video ASCII diffs each frame's grid against the
  grid last painted into the same pool buffer and repaints (and
  damages) only changed cells, so mostly-static scenes cost far
  less than a full repaint every frame.
  Glyphs use the public-domain misc-fixed 7×13 bitmap font from
  `golang.org/x/image/font/basicfont`.
