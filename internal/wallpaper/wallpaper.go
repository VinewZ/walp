// Package wallpaper connects to a Wayland compositor and displays
// an image as a background layer-shell surface on every output.
package wallpaper

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vcaesar/go-wayland/client"
	foreigntoplevel "github.com/vcaesar/go-wayland/wlr/foreign-toplevel-management-v1"
	layershell "github.com/vcaesar/go-wayland/wlr/layer-shell-v1"
	"github.com/vinewz/walp/internal/render"
	"github.com/vinewz/walp/internal/shmbuf"
	"github.com/vinewz/walp/internal/video"
)

const namespace = "walp"

// hiddenTimeout is how long frame callbacks may stay silent before
// the wallpaper counts as occluded (a fullscreen/maximized window
// covers every output) and video playback pauses — the same
// deadman-switch idea mpvpaper uses, and the behaviour behind
// Wallpaper Engine's "Pause" performance option.
const hiddenTimeout = 2 * time.Second

// debugEnabled gates transition logging (pause/resume/decoder
// lifecycle) behind WALP_DEBUG=1, for diagnosing hidden-desktop
// behaviour per compositor.
var debugEnabled = os.Getenv("WALP_DEBUG") != ""

// DefaultASCIICols is the column count for a bare WALP_ASCII=1.
const DefaultASCIICols = 160

// asciiColsFromEnv parses WALP_ASCII: unset/"0" disables colored
// ASCII mode, "1" selects defaultASCIICols, otherwise it is the
// column count (20..1000).
func asciiColsFromEnv() (int, error) {
	v := os.Getenv("WALP_ASCII")
	if v == "" || v == "0" {
		return 0, nil
	}
	if v == "1" {
		return DefaultASCIICols, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 20 || n > 1000 {
		return 0, fmt.Errorf("invalid WALP_ASCII=%q: want a column count 20..1000 (or 1 for %d)", v, DefaultASCIICols)
	}
	return n, nil
}

func debugf(format string, args ...any) {
	if debugEnabled {
		log.Printf("walp: "+format, args...)
	}
}

// Run connects to the compositor, displays the image or video at
// path as the wallpaper and blocks dispatching events until ctx is
// cancelled or a fatal protocol error occurs.
//
// The input is validated before connecting (so a bad path fails
// fast). For still images the decoded form is deliberately not
// retained: painting happens only on configure events, so each
// paint re-decodes from disk and releases the copy. Videos are
// decoded by a system ffmpeg subprocess (see internal/video) into
// a latest-frame slot; nothing video-sized is retained either.
func Run(ctx context.Context, path string) error {
	asciiCols, err := asciiColsFromEnv()
	if err != nil {
		return err
	}
	app := &app{
		path:      path,
		video:     classify(path),
		asciiCols: asciiCols,
		formats:   make(map[client.ShmFormat]bool),
		outputs:   make(map[uint32]*output),
		toplevels: make(map[*foreigntoplevel.ForeignToplevelHandle]*toplevelState),
	}
	if app.video {
		info, err := video.Probe(path)
		if err != nil {
			return err
		}
		app.info = info
		app.fps = info.DecodeFPS()
	} else {
		if _, err := render.DecodeImage(path); err != nil {
			return err
		}
		releaseHeap()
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
	path  string // wallpaper image or video path
	video bool   // true when path is a video (ffmpeg-decoded)

	// Colored ASCII mode (WALP_ASCII): when asciiCols > 0, paints
	// go through render's ASCII conversion instead of Fill. The
	// grid cache lets same-size outputs share one conversion of a
	// video frame version; dispatch-goroutine only.
	asciiCols    int
	asciiGrid    *render.ASCIIGrid
	asciiGridVer uint64

	// Video state. lastPainted is touched only on the dispatch
	// goroutine; decoder and the visibility atomics are shared
	// with the deadman watcher goroutine.
	info         *video.Info
	fps          int
	decoder      atomic.Pointer[video.Decoder]
	lastPainted  uint64
	paused       atomic.Bool
	sawCallback  atomic.Bool
	lastCallback atomic.Int64 // unix nano of latest wl_surface.frame done
	stopWatch    chan struct{}
	watchDone    chan struct{}

	// Hidden-desktop detection, two signals OR-ed by updatePaused:
	// foreignHidden (every output has a fullscreen/maximized
	// toplevel — primary; Hyprland keeps firing frame callbacks
	// for occluded surfaces, so the deadman alone never triggers
	// there) and callbackHidden (frame-callback silence — fallback
	// for compositors that throttle callbacks when occluded).
	toplevels      map[*foreigntoplevel.ForeignToplevelHandle]*toplevelState
	foreignHidden  atomic.Bool
	callbackHidden atomic.Bool
	pauseMu        sync.Mutex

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
	buffer  *shmbuf.Buffer // still-image path: one buffer at a time

	// Video path: rotating pool plus the outstanding frame callback.
	pool    *shmbuf.Pool
	frameCb *client.Callback
	current *shmbuf.Buffer // last buffer attached (for re-commit)
	primed  bool           // placeholder buffer committed; callbacks flow

	// ASCII video diffing: last grid painted into each pool buffer,
	// so a repainted buffer only needs its changed cells updated
	// (buffers rotate, so the comparison basis is per-buffer).
	// Keyed to the buffer size it was built for; a resize resets it
	// (the pool destroys old-size buffers, orphaning their entries).
	lastGrid   map[*shmbuf.Buffer]*render.ASCIIGrid
	lastGridWH [2]int

	width, height    uint32 // last configured logical size
	bufferW, bufferH int32  // size of the current buffer, in pixels

	destroyed bool
}

// toplevelState tracks one foreign toplevel for hidden-desktop
// detection: which outputs it is on (by registry global name) and
// whether it currently covers them (fullscreen or maximized).
type toplevelState struct {
	appID      string
	outputs    map[uint32]bool
	fullscreen bool
	maximized  bool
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
	if a.video {
		a.stopWatch = make(chan struct{})
		a.watchDone = make(chan struct{})
		go a.watchVisibility()
	}

	// Closing the connection is how a blocked Dispatch is woken up
	// on shutdown; the loop then observes ctx.Err() and exits cleanly.
	go func() {
		<-ctx.Done()
		_ = a.display.Context().Close()
	}()

	for {
		// Prefer a clean shutdown over a fatal recorded by a paint
		// that raced the ctx-driven connection close (its writes
		// fail with "use of closed network connection").
		if ctx.Err() != nil {
			return nil
		}
		if a.fatal != nil {
			return a.fatal
		}
		if err := a.display.Context().Dispatch(); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if a.fatal != nil {
				return a.fatal
			}
			return fmt.Errorf("dispatch: %w", err)
		}
	}
}

// close tears down all surfaces and the connection. Errors are
// ignored: by the time shutdown runs the connection is usually
// already closed, and the compositor cleans up after a disconnect.
func (a *app) close() {
	if a.stopWatch != nil {
		close(a.stopWatch)
		<-a.watchDone
	}
	if dec := a.decoder.Load(); dec != nil {
		dec.Close()
		a.decoder.Store(nil)
	}
	for _, out := range a.outputs {
		a.destroyOutput(out)
	}
	_ = a.display.Context().Close()
}

// watchVisibility is the deadman watcher (fallback signal): while
// the compositor keeps firing wl_surface.frame callbacks the
// desktop is visible; silence for hiddenTimeout sets
// callbackHidden. Resume is driven from onFrameCallback. The
// primary signal on compositors like Hyprland, which keep firing
// callbacks for occluded surfaces, is foreign-toplevel tracking
// below; updatePaused combines the two.
func (a *app) watchVisibility() {
	defer close(a.watchDone)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-a.stopWatch:
			return
		case <-ticker.C:
		}
		if !a.sawCallback.Load() {
			continue
		}
		last := time.Unix(0, a.lastCallback.Load())
		a.callbackHidden.Store(time.Since(last) >= hiddenTimeout)
		a.updatePaused()
	}
}

// updatePaused applies the combined hidden state to the decoder:
// pause (ffmpeg blocks on its pipe, CPU drops to ~0, retained
// frames released) when hidden by either signal, resume when
// neither signal holds. Safe to call from any goroutine.
func (a *app) updatePaused() {
	a.pauseMu.Lock()
	defer a.pauseMu.Unlock()
	hidden := a.foreignHidden.Load() || a.callbackHidden.Load()
	if hidden && !a.paused.Load() {
		a.paused.Store(true)
		debugf("desktop hidden (foreign=%v callbacks-silent=%v) — pausing video",
			a.foreignHidden.Load(), a.callbackHidden.Load())
		if dec := a.decoder.Load(); dec != nil {
			dec.SetPaused(true)
		}
		releaseHeap()
	} else if !hidden && a.paused.Load() {
		a.paused.Store(false)
		debugf("desktop visible again — resuming video")
		if dec := a.decoder.Load(); dec != nil {
			dec.SetPaused(false)
		}
	}
}

// onToplevel registers a foreign toplevel handle and wires its
// events into the hidden-desktop recomputation.
func (a *app) onToplevel(e foreigntoplevel.ForeignToplevelManagerToplevelEvent) {
	handle := e.Toplevel
	st := &toplevelState{outputs: make(map[uint32]bool)}
	a.toplevels[handle] = st

	handle.SetAppIdHandler(func(ev foreigntoplevel.ForeignToplevelHandleAppIdEvent) {
		st.appID = ev.AppId
	})
	handle.SetStateHandler(func(ev foreigntoplevel.ForeignToplevelHandleStateEvent) {
		st.fullscreen = stateHas(ev.State, uint32(foreigntoplevel.ForeignToplevelHandleStateFullscreen))
		st.maximized = stateHas(ev.State, uint32(foreigntoplevel.ForeignToplevelHandleStateMaximized))
		a.recomputeForeignHidden()
	})
	handle.SetOutputEnterHandler(func(ev foreigntoplevel.ForeignToplevelHandleOutputEnterEvent) {
		if name, ok := a.outputGlobalName(ev.Output); ok {
			st.outputs[name] = true
		}
		a.recomputeForeignHidden()
	})
	handle.SetOutputLeaveHandler(func(ev foreigntoplevel.ForeignToplevelHandleOutputLeaveEvent) {
		if name, ok := a.outputGlobalName(ev.Output); ok {
			delete(st.outputs, name)
		}
		a.recomputeForeignHidden()
	})
	handle.SetDoneHandler(func(foreigntoplevel.ForeignToplevelHandleDoneEvent) {
		a.recomputeForeignHidden()
	})
	handle.SetClosedHandler(func(foreigntoplevel.ForeignToplevelHandleClosedEvent) {
		delete(a.toplevels, handle)
		a.recomputeForeignHidden()
	})
}

// recomputeForeignHidden sets foreignHidden when every output has
// at least one fullscreen-or-maximized toplevel on it.
func (a *app) recomputeForeignHidden() {
	if len(a.outputs) == 0 {
		a.foreignHidden.Store(false)
		return
	}
	blocked := make(map[uint32]bool)
	for _, st := range a.toplevels {
		if !st.fullscreen && !st.maximized {
			continue
		}
		for name := range st.outputs {
			blocked[name] = true
		}
	}
	hidden := true
	for name := range a.outputs {
		if !blocked[name] {
			hidden = false
			break
		}
	}
	if a.foreignHidden.CompareAndSwap(!hidden, hidden) {
		debugf("foreign-toplevel hidden=%v (%d/%d outputs blocked)", hidden, len(blocked), len(a.outputs))
	}
	a.updatePaused()
}

// outputGlobalName maps a wl_output proxy to its registry global name.
func (a *app) outputGlobalName(proto *client.Output) (uint32, bool) {
	for name, out := range a.outputs {
		if out.protocol == proto {
			return name, true
		}
	}
	return 0, false
}

// stateHas reports whether a foreign-toplevel state array (packed
// little-endian uint32s) contains want.
func stateHas(state []byte, want uint32) bool {
	for len(state) >= 4 {
		if binary.LittleEndian.Uint32(state) == want {
			return true
		}
		state = state[4:]
	}
	return false
}

// releaseHeap forces a collection and returns idle heap pages to
// the OS. Callers are points where large transients just became
// unreachable (still-image decode, video pause), so the pause is
// worth the steady-state RSS it saves.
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
	case foreigntoplevel.ForeignToplevelManagerInterfaceName:
		if a.video {
			manager := foreigntoplevel.NewForeignToplevelManager(ctx)
			manager.SetToplevelHandler(a.onToplevel)
			a.bindGlobal(e, manager)
			return
		}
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
	resized := out.width != e.Width || out.height != e.Height
	out.width, out.height = e.Width, e.Height
	if e.Width == 0 || e.Height == 0 {
		return
	}
	if a.video {
		if resized {
			out.primed = false // old-size buffers are discarded by the pool
		}
		a.onVideoConfigure(out)
		return
	}
	if err := a.renderOutput(out); err != nil {
		a.fail(err)
	}
}

// onVideoConfigure handles a size change during video playback:
// restart the decoder larger when the new size demands it, prime
// the surface with a placeholder buffer so frame callbacks flow
// even before the first decoded frame, and (re)arm the frame
// callback that drives painting.
func (a *app) onVideoConfigure(out *output) {
	a.maybeResizeDecoder()
	// Request BEFORE the primer commit: wlroots schedules frame
	// callbacks for commits made after the request, so the reverse
	// order can leave the callback pending forever.
	a.requestFrame(out)
	if err := a.primeOutput(out); err != nil {
		a.fail(err)
		return
	}
}

// primeOutput commits one (black) buffer so the surface is mapped
// and the compositor schedules frame callbacks for it; without a
// buffer a surface may never be presented and callbacks may never
// fire, deadlocking the first real frame. Real frames replace it
// from the pool on the next callback.
func (a *app) primeOutput(out *output) error {
	if out.primed {
		return nil
	}
	bufferW := int32(out.width) * out.scale
	bufferH := int32(out.height) * out.scale
	if out.pool == nil {
		out.pool = shmbuf.NewPool(a.shm, a.format)
	}
	buffer, err := out.pool.Acquire(bufferW, bufferH)
	if err != nil {
		if errors.Is(err, shmbuf.ErrExhausted) {
			return nil // retry on a later configure/callback
		}
		return err
	}
	if err := a.attachBuffer(out, buffer, bufferW, bufferH); err != nil {
		return err
	}
	out.current = buffer
	out.primed = true
	return nil
}

// attachBuffer sets scale, attaches buffer and commits it with
// full-surface damage.
func (a *app) attachBuffer(out *output, buffer *shmbuf.Buffer, bufferW, bufferH int32) error {
	return a.attachBufferDamage(out, buffer, bufferW, bufferH,
		[]image.Rectangle{image.Rect(0, 0, int(bufferW), int(bufferH))})
}

// attachBufferDamage is attachBuffer with explicit damage rects
// (buffer coordinates). An empty rect list commits with no damage:
// the buffer content is already on screen unchanged, but the
// commit still paces the armed frame callback.
func (a *app) attachBufferDamage(out *output, buffer *shmbuf.Buffer, bufferW, bufferH int32, damage []image.Rectangle) error {
	if out.scale != 1 {
		if err := out.surface.SetBufferScale(out.scale); err != nil {
			return fmt.Errorf("set buffer scale: %w", err)
		}
	}
	if err := out.surface.Attach(buffer.WLBuffer(), 0, 0); err != nil {
		return fmt.Errorf("attach buffer: %w", err)
	}
	for _, r := range damage {
		if err := out.surface.DamageBuffer(int32(r.Min.X), int32(r.Min.Y), int32(r.Dx()), int32(r.Dy())); err != nil {
			return fmt.Errorf("damage buffer: %w", err)
		}
	}
	if err := out.surface.Commit(); err != nil {
		return fmt.Errorf("commit buffer: %w", err)
	}
	return nil
}

// requestFrame arms one wl_surface.frame callback on out, unless
// one is already outstanding.
func (a *app) requestFrame(out *output) {
	if out.destroyed || out.frameCb != nil || out.surface == nil {
		return
	}
	cb, err := out.surface.Frame()
	if err != nil {
		a.fail(fmt.Errorf("request frame callback: %w", err))
		return
	}
	out.frameCb = cb
	cb.SetDoneHandler(func(client.CallbackDoneEvent) {
		a.onFrameCallback(out)
	})
}

// onFrameCallback runs on the dispatch goroutine at display rate:
// record visibility, resume a paused decoder, re-arm the callback
// BEFORE painting (so the commit below is the one it paces), paint
// the newest frame if one arrived, and re-commit the current
// buffer when nothing new arrived — a bare request with no
// following commit may never be signalled.
func (a *app) onFrameCallback(out *output) {
	out.frameCb = nil
	if out.destroyed {
		return
	}
	a.lastCallback.Store(time.Now().UnixNano())
	a.sawCallback.Store(true)
	a.callbackHidden.Store(false)
	a.updatePaused()
	a.requestFrame(out)
	if !a.paintVideoFrame() {
		a.recommitCurrent(out)
	}
}

// recommitCurrent re-attaches out's current buffer so the frame
// callback armed in onFrameCallback gets a following commit to be
// signalled for, keeping the vsync cycle alive while the decoder
// catches up.
func (a *app) recommitCurrent(out *output) {
	if out.current == nil || out.destroyed {
		return
	}
	bufferW := int32(out.width) * out.scale
	bufferH := int32(out.height) * out.scale
	if err := a.attachBuffer(out, out.current, bufferW, bufferH); err != nil {
		a.fail(err)
	}
}

// paintVideoFrame paints the newest decoded frame onto every
// visible output. Equal-size outputs take the memcpy fast path in
// FillPixels; smaller outputs are centre-crop downscaled from the
// shared frame. Outputs whose pool is exhausted keep their last
// frame and retry next callback.
func (a *app) paintVideoFrame() bool {
	dec := a.decoder.Load()
	if dec == nil {
		if err := a.startDecoder(0); err != nil {
			a.fail(err)
			return false
		}
		dec = a.decoder.Load()
	}
	if dec == nil {
		return false // no configure yet; primer/callback will retry
	}
	if err := dec.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return false // deliberate shutdown
		}
		a.fail(err)
		return false
	}

	frame, version, ok := dec.Latest()
	if !ok || version == a.lastPainted {
		return false
	}
	painted := false
	for _, out := range a.outputs {
		if out.destroyed || out.surface == nil || out.width == 0 || !out.primed {
			continue
		}
		bufferW := int32(out.width) * out.scale
		bufferH := int32(out.height) * out.scale
		buffer, err := out.pool.Acquire(bufferW, bufferH)
		if err != nil {
			if errors.Is(err, shmbuf.ErrExhausted) {
				continue
			}
			a.fail(err)
			return false
		}
		var grid *render.ASCIIGrid
		var damage []image.Rectangle
		if a.asciiCols > 0 {
			if out.lastGridWH != [2]int{int(bufferW), int(bufferH)} {
				out.lastGrid, out.lastGridWH = nil, [2]int{int(bufferW), int(bufferH)}
			}
			grid = a.asciiGridFor(frame, version, int(bufferW), int(bufferH))
			// Diff against the grid last painted into THIS buffer;
			// unchanged cells (and their damage) are skipped.
			damage = render.PaintASCIIChanged(buffer.Data(), int(bufferW*4),
				int(bufferW), int(bufferH), grid, out.lastGrid[buffer])
		} else {
			render.FillPixels(buffer.Data(), int(bufferW*4), int(bufferW), int(bufferH),
				frame.Pix, frame.Width, frame.Height, 2, 1, 0)
		}
		var attachErr error
		if a.asciiCols > 0 {
			attachErr = a.attachBufferDamage(out, buffer, bufferW, bufferH, damage)
		} else {
			attachErr = a.attachBuffer(out, buffer, bufferW, bufferH)
		}
		if err := attachErr; err != nil {
			a.fail(err)
			return false
		}
		if a.asciiCols > 0 {
			if out.lastGrid == nil {
				out.lastGrid = make(map[*shmbuf.Buffer]*render.ASCIIGrid)
			}
			out.lastGrid[buffer] = grid
		}
		out.current = buffer
		painted = true
	}
	if painted {
		a.lastPainted = version
	}
	return painted
}

// asciiGridFor returns the colored-ASCII grid for one video frame
// version at the given output size, reusing the cached conversion
// when version and dimensions match (the common case: several
// same-size outputs painting one frame).
func (a *app) asciiGridFor(frame *video.Frame, version uint64, dstW, dstH int) *render.ASCIIGrid {
	cols, rows := render.ASCIIDims(a.asciiCols, dstW, dstH)
	if a.asciiGrid != nil && a.asciiGridVer == version &&
		a.asciiGrid.Cols == cols && a.asciiGrid.Rows == rows {
		return a.asciiGrid
	}
	grid := render.ConvertPixels(frame.Pix, frame.Width, frame.Height, 2, 1, 0, dstW, dstH, a.asciiCols)
	a.asciiGrid, a.asciiGridVer = grid, version
	return grid
}

// neededSize returns the largest buffer size across outputs with a
// known configure — the size the shared decoder must produce.
func (a *app) neededSize() (int, int) {
	var w, h int
	for _, out := range a.outputs {
		if out.width == 0 {
			continue
		}
		w = max(w, int(out.width)*int(out.scale))
		h = max(h, int(out.height)*int(out.scale))
	}
	return w, h
}

// maybeResizeDecoder restarts the decoder at a larger size when a
// configure demands it, resuming at the tracked playback position.
// Smaller outputs are handled by downscaling the shared frame, so
// only growth restarts.
func (a *app) maybeResizeDecoder() {
	dec := a.decoder.Load()
	if dec == nil {
		return
	}
	w, h := a.neededSize()
	if w <= dec.Width() && h <= dec.Height() {
		return
	}
	if err := a.startDecoder(dec.Position()); err != nil {
		a.fail(err)
	}
}

// startDecoder (re)starts ffmpeg at the currently needed size and
// the given playback position in seconds. Must run on the dispatch
// goroutine (or before the loop starts).
func (a *app) startDecoder(pos float64) error {
	w, h := a.neededSize()
	if w == 0 || h == 0 {
		return nil // no configure yet; retried at paint time
	}
	if info := a.info; info != nil && info.Duration > 0 && pos >= info.Duration {
		pos = pos - float64(int(pos/info.Duration))*info.Duration
	}
	if old := a.decoder.Load(); old != nil {
		old.Close()
	}
	dec, err := video.Start(a.path, w, h, a.fps, pos)
	if err != nil {
		return err
	}
	a.decoder.Store(dec)
	debugf("decoder started: %dx%d @ %dfps from %.1fs", w, h, a.fps, pos)
	a.lastPainted = 0
	if a.paused.Load() {
		dec.SetPaused(true)
	}
	return nil
}

func (a *app) onOutputScale(out *output, factor int32) {
	if factor <= 0 || factor == out.scale {
		return
	}
	out.scale = factor
	// A scale change does not always come with a new configure.
	if out.surface == nil || out.width == 0 {
		return
	}
	if a.video {
		out.primed = false
		a.onVideoConfigure(out)
		return
	}
	if err := a.renderOutput(out); err != nil {
		a.fail(err)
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
	paint := render.FillFile
	if a.asciiCols > 0 {
		paint = func(dst []byte, stride, dstW, dstH int, path string) error {
			return render.FillFileASCII(dst, stride, dstW, dstH, path, a.asciiCols)
		}
	}
	if err := paint(buffer.Data(), int(bufferW*4), int(bufferW), int(bufferH), a.path); err != nil {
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
	if out.pool != nil {
		out.pool.Destroy()
		out.pool = nil
		out.current = nil
		out.lastGrid = nil
	}
	if out.frameCb != nil {
		_ = out.frameCb.Destroy()
		out.frameCb = nil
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

// videoExtensions are container suffixes treated as video without
// probing content. Anything else falls back to a magic-byte sniff
// for the supported still formats (PNG/JPEG).
var videoExtensions = map[string]bool{
	".mp4": true, ".m4v": true, ".mkv": true, ".webm": true,
	".mov": true, ".avi": true, ".ts": true, ".mpg": true,
	".mpeg": true, ".wmv": true, ".flv": true, ".3gp": true,
}

// classify reports whether path should be handled as a video.
// Known image extensions and PNG/JPEG magic bytes say still;
// known video extensions say video; anything else is sniffed.
func classify(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg":
		return false
	}
	if videoExtensions[strings.ToLower(filepath.Ext(path))] {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false // let the image path produce the open error
	}
	defer f.Close()
	var magic [3]byte
	if _, err := f.Read(magic[:]); err != nil {
		return false
	}
	if magic[0] == 0x89 && magic[1] == 'P' && magic[2] == 'N' {
		return false
	}
	if magic[0] == 0xff && magic[1] == 0xd8 && magic[2] == 0xff {
		return false
	}
	return true
}
