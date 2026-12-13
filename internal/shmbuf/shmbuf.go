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

	buffer := &Buffer{wlBuffer: wlBuffer, data: data}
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
	if b.retired {
		b.Destroy()
	}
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
