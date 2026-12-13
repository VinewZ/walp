// Package shmbuf manages wl_buffer objects backed by memfd shared
// memory: allocation, mmap, and the release-aware lifecycle.
package shmbuf

import (
	"fmt"

	"github.com/vcaesar/go-wayland/client"
	"golang.org/x/sys/unix"
)

// Buffer is a wl_buffer backed by a memfd the client mmapped.
//
// A buffer must not be destroyed while the compositor may still be
// reading it, so retirement is two-phase: Retire marks it, and it is
// actually destroyed once the compositor sends the release event (or
// immediately if that already happened).
type Buffer struct {
	wlBuffer *client.Buffer
	data     []byte // mmapped backing store, len == stride*height
	width    int32
	height   int32

	inUse     bool // attached or awaiting compositor release
	released  bool
	retired   bool
	destroyed bool
}

// New allocates a width×height buffer in the given wl_shm format
// from shm and returns it ready to be painted into via Data.
func New(shm *client.Shm, format client.ShmFormat, width, height int32) (*Buffer, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid buffer size %dx%d", width, height)
	}
	stride := width * 4
	size := int(stride) * int(height)

	fd, err := unix.MemfdCreate("walp-buffer", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("memfd_create: %w", err)
	}
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("ftruncate buffer: %w", err)
	}

	pool, err := shm.CreatePool(fd, int32(size))
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("create shm pool: %w", err)
	}

	data, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	// The pool request already carried the fd to the compositor;
	// our copy is only needed for mmap above.
	_ = unix.Close(fd)
	if err != nil {
		return nil, fmt.Errorf("mmap buffer: %w", err)
	}

	wlBuffer, err := pool.CreateBuffer(0, width, height, stride, uint32(format))
	if err != nil {
		unix.Munmap(data)
		return nil, fmt.Errorf("create shm buffer: %w", err)
	}
	// A created buffer keeps the pool alive on the server side, so
	// the pool itself can be destroyed as soon as the buffer exists.
	_ = pool.Destroy()

	buffer := &Buffer{wlBuffer: wlBuffer, data: data, width: width, height: height}
	wlBuffer.SetReleaseHandler(func(client.BufferReleaseEvent) {
		buffer.onRelease()
	})
	return buffer, nil
}

// WLBuffer returns the underlying wl_buffer, for wl_surface.attach.
func (b *Buffer) WLBuffer() *client.Buffer { return b.wlBuffer }

// Data returns the mmapped pixel storage to paint into. Each row is
// width*4 bytes; the slice has length width*height*4.
func (b *Buffer) Data() []byte { return b.data }

// Retire marks the buffer replaced. It is destroyed as soon as the
// compositor releases it.
func (b *Buffer) Retire() {
	b.retired = true
	if b.released {
		b.Destroy()
	}
}

func (b *Buffer) onRelease() {
	b.released = true
	b.inUse = false
	if b.retired {
		b.Destroy()
	}
}

// Pool is a small ring of same-size buffers for animated content:
// video paints every frame, so allocating a fresh memfd per frame
// would churn. Acquire hands back a buffer the compositor has
// released (safe to repaint), allocating new ones up to a cap;
// beyond the cap it reports ErrExhausted and the caller skips the
// frame — the compositor will call again at the next vsync.
type Pool struct {
	shm    *client.Shm
	format client.ShmFormat
	max    int
	bufs   []*Buffer
}

// ErrExhausted is returned by Pool.Acquire when every buffer is
// still in use by the compositor.
var ErrExhausted = fmt.Errorf("buffer pool exhausted")

// maxPoolBuffers keeps one buffer on screen, one being painted,
// and one spare for release-event timing jitter.
const maxPoolBuffers = 3

// NewPool creates an empty pool for buffers from shm in format.
func NewPool(shm *client.Shm, format client.ShmFormat) *Pool {
	return &Pool{shm: shm, format: format, max: maxPoolBuffers}
}

// Acquire returns a released width×height buffer marked in use, or
// allocates one if the pool has room. Buffers of a different size
// (after an output resize) are destroyed and forgotten.
func (p *Pool) Acquire(width, height int32) (*Buffer, error) {
	kept := p.bufs[:0]
	for _, b := range p.bufs {
		if b.width == width && b.height == height {
			kept = append(kept, b)
		} else {
			b.Destroy()
		}
	}
	p.bufs = kept

	for _, b := range p.bufs {
		if !b.inUse {
			b.inUse = true
			return b, nil
		}
	}
	if len(p.bufs) >= p.max {
		return nil, ErrExhausted
	}
	b, err := New(p.shm, p.format, width, height)
	if err != nil {
		return nil, err
	}
	b.inUse = true
	p.bufs = append(p.bufs, b)
	return b, nil
}

// Destroy releases every pooled buffer. The pool stays usable:
// Acquire allocates afresh.
func (p *Pool) Destroy() {
	for _, b := range p.bufs {
		b.Destroy()
	}
	p.bufs = nil
}

// Destroy releases the wl_buffer and the mapping. It is idempotent.
func (b *Buffer) Destroy() {
	if b.destroyed {
		return
	}
	b.destroyed = true
	// Best-effort: the connection may already be gone during shutdown.
	_ = b.wlBuffer.Destroy()
	_ = unix.Munmap(b.data)
	b.data = nil
}
