// Command walp displays an image as a wallpaper on every Wayland output
// using the wlr layer-shell protocol.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

const usage = "usage: walp <image>"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "walp: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Printf("%s\n\nDisplay an image as a wallpaper on every Wayland output.\n\nArguments:\n  <image>  path to a PNG or JPEG image\n", usage)
		return nil
	}
	if len(args) != 1 {
		return errors.New(usage)
	}

	// Decode before connecting so a bad path fails fast, without
	// leaving a half-initialised client attached to the compositor.
	img, err := decodeImage(args[0])
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app := newApp(img)
	if err := app.connect(); err != nil {
		return err
	}
	defer app.close()

	return app.run(ctx)
}
