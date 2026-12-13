# walp

Display an image as a wallpaper on every Wayland output, using the
`wlr-layer-shell` protocol (background layer).

The image is scaled to *fill* each output: it covers the whole screen
without distortion, centre-cropping any overflow. One surface is
created per output and follows output hotplug and scale changes.

## Usage

```sh
walp <image>
```

`<image>` is the path to a PNG or JPEG file — the only argument.
`walp` keeps running until terminated (`SIGINT`/`SIGTERM`); to change
the wallpaper, stop it and start it again with the new image.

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
