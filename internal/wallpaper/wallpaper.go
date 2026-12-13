// Package wallpaper connects to a Wayland compositor and displays
// an image as a background layer-shell surface on every output.
package wallpaper

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/vcaesar/go-wayland/client"
	layershell "github.com/vcaesar/go-wayland/wlr/layer-shell-v1"
	"github.com/vinewz/walp/internal/render"
	"github.com/vinewz/walp/internal/shmbuf"
)

const namespace = "walp"

// Run connects to the compositor, displays the image at path as the
// wallpaper and blocks dispatching events until ctx is cancelled or
// a fatal protocol error occurs.
//
// The image is validated before connecting (so a bad path fails
// fast) but deliberately not retained: its decoded form can be tens
// of megabytes, and painting happens only on configure events, so
// each paint re-decodes from disk and releases the copy.
func Run(ctx context.Context, path string) error {
	if _, err := render.DecodeImage(path); err != nil {
		return err
	}
	releaseHeap()

	app := &app{
		path:    path,
		formats: make(map[client.ShmFormat]bool),
		outputs: make(map[uint32]*output),
	}
	if err := app.connect(); err != nil {
		return err
	}
	defer app.close()
	return app.loop(ctx)
}

// app holds the Wayland connection and every bound global. All
// protocol traffic happens on a single goroutine (the dispatch loop,
// and setup before it), so no locking is needed.
type app struct {
	path string // wallpaper image, re-decoded on every paint

	display    *client.Display
	registry   *client.Registry
	compositor *client.Compositor
	shm        *client.Shm
	layerShell *layershell.LayerShell

	formats map[client.ShmFormat]bool
	format  client.ShmFormat

	outputs map[uint32]*output // keyed by registry global name
	ready   bool               // initial globals processed; hotplug may create surfaces

	fatal error // first fatal error from an event handler, if any
}

// output tracks one wl_output and, once created, its layer surface.
type output struct {
	globalName uint32
	protocol   *client.Output
	name       string
	scale      int32

	surface *client.Surface
	layer   *layershell.LayerSurface
	buffer  *shmbuf.Buffer

	width, height    uint32 // last configured logical size
	bufferW, bufferH int32  // size of the current buffer, in pixels

	destroyed bool
}

// connect establishes the connection, binds the required globals and
// creates a layer surface on every output that already exists.
func (a *app) connect() error {
	display, err := client.Connect("")
	if err != nil {
		return fmt.Errorf("connect to Wayland compositor: %w", err)
	}
	a.display = display

	registry, err := display.GetRegistry()
	if err != nil {
		return fmt.Errorf("get registry: %w", err)
	}
	a.registry = registry
	registry.SetGlobalHandler(a.onGlobal)
	registry.SetGlobalRemoveHandler(func(e client.RegistryGlobalRemoveEvent) {
		if out := a.outputs[e.Name]; out != nil {
			a.destroyOutput(out)
		}
	})

	// Two roundtrips: the first delivers the global list, the second
	// guarantees the wl_shm format events have also been delivered.
	for range 2 {
		if err := display.Roundtrip(); err != nil {
			if a.fatal != nil {
				return a.fatal
			}
			return fmt.Errorf("registry roundtrip: %w", err)
		}
	}
	if a.fatal != nil {
		return a.fatal
	}

	var missing []string
	if a.compositor == nil {
		missing = append(missing, client.CompositorInterfaceName)
	}
	if a.shm == nil {
		missing = append(missing, client.ShmInterfaceName)
	}
	if a.layerShell == nil {
		missing = append(missing, layershell.LayerShellInterfaceName)
	}
	if len(missing) > 0 {
		return fmt.Errorf("compositor does not support required protocol(s): %s", strings.Join(missing, ", "))
	}

	switch {
	case a.formats[client.ShmFormatXrgb8888]:
		a.format = client.ShmFormatXrgb8888
	case a.formats[client.ShmFormatArgb8888]:
		a.format = client.ShmFormatArgb8888
	default:
		return fmt.Errorf("compositor wl_shm advertises neither XRGB8888 nor ARGB8888")
	}

	for _, out := range a.outputs {
		if err := a.createOutputSurface(out); err != nil {
			return err
		}
	}
	a.ready = true
	return nil
}

// loop blocks in the dispatch loop until ctx is cancelled (signal)
// or a fatal protocol error occurs.
func (a *app) loop(ctx context.Context) error {
	// Closing the connection is how a blocked Dispatch is woken up
	// on shutdown; the loop then observes ctx.Err() and exits cleanly.
	go func() {
		<-ctx.Done()
		_ = a.display.Context().Close()
	}()

	for {
		if a.fatal != nil {
			return a.fatal
		}
		if err := a.display.Context().Dispatch(); err != nil {
			if a.fatal != nil {
				return a.fatal
			}
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("dispatch: %w", err)
		}
	}
}

// close tears down all surfaces and the connection. Errors are
// ignored: by the time shutdown runs the connection is usually
// already closed, and the compositor cleans up after a disconnect.
func (a *app) close() {
	for _, out := range a.outputs {
		a.destroyOutput(out)
	}
	_ = a.display.Context().Close()
}

// releaseHeap forces a collection and returns idle heap pages to
// the OS. Painting is rare (configure events only), so the pause is
// irrelevant next to the steady-state RSS it saves.
func releaseHeap() {
	runtime.GC()
	debug.FreeOSMemory()
}

// fail records the first fatal error and unblocks the dispatch loop
// by closing the connection.
func (a *app) fail(err error) {
	if a.fatal == nil {
		a.fatal = err
	}
	_ = a.display.Context().Close()
}

func (a *app) onGlobal(e client.RegistryGlobalEvent) {
	ctx := a.display.Context()

	switch e.Interface {
	case client.CompositorInterfaceName:
		a.compositor = client.NewCompositor(ctx)
		a.bindGlobal(e, a.compositor)
	case client.ShmInterfaceName:
		a.shm = client.NewShm(ctx)
		a.shm.SetFormatHandler(func(ev client.ShmFormatEvent) {
			a.formats[client.ShmFormat(ev.Format)] = true
		})
		a.bindGlobal(e, a.shm)
	case layershell.LayerShellInterfaceName:
		a.layerShell = layershell.NewLayerShell(ctx)
		a.bindGlobal(e, a.layerShell)
	case client.OutputInterfaceName:
		out := &output{globalName: e.Name, scale: 1}
		out.protocol = client.NewOutput(ctx)
		out.protocol.SetNameHandler(func(ev client.OutputNameEvent) {
			out.name = ev.Name
		})
		out.protocol.SetScaleHandler(func(ev client.OutputScaleEvent) {
			a.onOutputScale(out, ev.Factor)
		})
		a.outputs[e.Name] = out
		a.bindGlobal(e, out.protocol)
		// Hotplugged after startup: create its surface now. During
		// startup this is deferred until all globals are known.
		if a.ready {
			if err := a.createOutputSurface(out); err != nil {
				a.fail(err)
			}
		}
	}
}

func (a *app) bindGlobal(e client.RegistryGlobalEvent, proxy client.Proxy) {
	if err := a.registry.Bind(e.Name, e.Interface, e.Version, proxy); err != nil {
		a.fail(fmt.Errorf("bind %s: %w", e.Interface, err))
	}
}

// createOutputSurface creates and commits a background layer surface
// anchored to all edges of out's output. The compositor replies with
// a configure event carrying the output's logical size.
func (a *app) createOutputSurface(out *output) error {
	surface, err := a.compositor.CreateSurface()
	if err != nil {
		return fmt.Errorf("create surface: %w", err)
	}
	layer, err := a.layerShell.GetLayerSurface(surface, out.protocol, uint32(layershell.LayerShellLayerBackground), namespace)
	if err != nil {
		return fmt.Errorf("get layer surface: %w", err)
	}

	anchorAll := layershell.LayerSurfaceAnchorTop | layershell.LayerSurfaceAnchorBottom |
		layershell.LayerSurfaceAnchorLeft | layershell.LayerSurfaceAnchorRight
	if err := layer.SetAnchor(uint32(anchorAll)); err != nil {
		return fmt.Errorf("set anchor: %w", err)
	}
	if err := layer.SetSize(0, 0); err != nil { // compositor proposes the size
		return fmt.Errorf("set size: %w", err)
	}
	if err := layer.SetExclusiveZone(-1); err != nil { // wallpaper reserves no space
		return fmt.Errorf("set exclusive zone: %w", err)
	}
	if err := layer.SetKeyboardInteractivity(uint32(layershell.LayerSurfaceKeyboardInteractivityNone)); err != nil {
		return fmt.Errorf("set keyboard interactivity: %w", err)
	}

	out.surface = surface
	out.layer = layer
	layer.SetConfigureHandler(func(ev layershell.LayerSurfaceConfigureEvent) {
		a.onConfigure(out, ev)
	})
	layer.SetClosedHandler(func(layershell.LayerSurfaceClosedEvent) {
		a.destroyOutput(out)
	})

	if err := surface.Commit(); err != nil {
		return fmt.Errorf("commit surface: %w", err)
	}
	return nil
}

func (a *app) onConfigure(out *output, e layershell.LayerSurfaceConfigureEvent) {
	if out.destroyed {
		return
	}
	// The configure must be acknowledged before attaching a buffer.
	if err := out.layer.AckConfigure(e.Serial); err != nil {
		a.fail(fmt.Errorf("ack configure: %w", err))
		return
	}
	out.width, out.height = e.Width, e.Height
	if e.Width == 0 || e.Height == 0 {
		return
	}
	if err := a.renderOutput(out); err != nil {
		a.fail(err)
	}
}

func (a *app) onOutputScale(out *output, factor int32) {
	if factor <= 0 || factor == out.scale {
		return
	}
	out.scale = factor
	// A scale change does not always come with a new configure.
	if out.surface != nil && out.width > 0 {
		if err := a.renderOutput(out); err != nil {
			a.fail(err)
		}
	}
}

// renderOutput paints the wallpaper into a new buffer sized to out's
// configured size × scale and commits it. It is a no-op when the
// current buffer already has the right size.
func (a *app) renderOutput(out *output) error {
	bufferW := int32(out.width) * out.scale
	bufferH := int32(out.height) * out.scale
	if out.buffer != nil && out.bufferW == bufferW && out.bufferH == bufferH {
		return nil
	}

	buffer, err := shmbuf.New(a.shm, a.format, bufferW, bufferH)
	if err != nil {
		return err
	}
	if err := render.FillFile(buffer.Data(), int(bufferW*4), int(bufferW), int(bufferH), a.path); err != nil {
		buffer.Destroy()
		return err
	}
	// The decoded source is tens of megabytes for large images and
	// now unreachable; hand its heap pages back to the OS instead of
	// letting the scavenger trickle them out, so steady-state RSS
	// stays at the per-output buffers plus the runtime baseline.
	releaseHeap()

	if out.scale != 1 {
		if err := out.surface.SetBufferScale(out.scale); err != nil {
			buffer.Destroy()
			return fmt.Errorf("set buffer scale: %w", err)
		}
	}
	if err := out.surface.Attach(buffer.WLBuffer(), 0, 0); err != nil {
		buffer.Destroy()
		return fmt.Errorf("attach buffer: %w", err)
	}
	if err := out.surface.DamageBuffer(0, 0, bufferW, bufferH); err != nil {
		buffer.Destroy()
		return fmt.Errorf("damage buffer: %w", err)
	}
	if err := out.surface.Commit(); err != nil {
		buffer.Destroy()
		return fmt.Errorf("commit buffer: %w", err)
	}

	old := out.buffer
	out.buffer, out.bufferW, out.bufferH = buffer, bufferW, bufferH
	if old != nil {
		old.Retire()
	}
	return nil
}

// destroyOutput tears down an output's surface and buffer. It is
// idempotent: closed events, global removal and shutdown may race.
func (a *app) destroyOutput(out *output) {
	if out.destroyed {
		return
	}
	out.destroyed = true
	delete(a.outputs, out.globalName)

	if out.buffer != nil {
		out.buffer.Destroy()
		out.buffer = nil
	}
	if out.layer != nil {
		_ = out.layer.Destroy()
	}
	if out.surface != nil {
		_ = out.surface.Destroy()
	}
	if out.protocol != nil {
		_ = out.protocol.Release()
	}
}
