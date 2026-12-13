// Command walp displays an image or video as a wallpaper on every
// Wayland output, using the wlr layer-shell protocol. Videos are
// decoded by the system's ffmpeg (must be in PATH).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/vinewz/walp/internal/wallpaper"
)

const usage = "usage: walp <image-or-video>"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "walp: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Printf("%s\n\nDisplay an image or video as a wallpaper on every Wayland output.\nVideos loop forever, pause while hidden behind other windows, and require ffmpeg in PATH.\n\nArguments:\n  <image-or-video>  path to a PNG/JPEG image or a video file (mp4, mkv, webm, …)\n\nEnvironment:\n  WALP_ASCII=<cols>  render as colored ASCII art with <cols> columns (1 = %d)\n  WALP_DEBUG=1       log pause/resume and decoder transitions\n", usage, wallpaper.DefaultASCIICols)
		return nil
	}
	if len(args) != 1 {
		return errors.New(usage)
	}

	// walp is a long-lived daemon whose live heap is tiny once the
	// wallpaper is painted; a tighter GC target keeps the idle heap
	// (and RSS) near that floor instead of the default 2x headroom.
	debug.SetGCPercent(50)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return wallpaper.Run(ctx, args[0])
}
