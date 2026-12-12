package main

import (
	"fmt"

	"github.com/vcaesar/go-wayland/client"
	"golang.org/x/sys/unix"
)

// shmBuffer is a wl_buffer backed by a memfd the client mmapped.
//
// A buffer must not be destroyed while the compositor may still be
// reading it, so retirement is two-phase: retire() marks it, and it is
// actually destroyed once the compositor sends the release event (or
// immediately if that already happened).
type shmBuffer struct {
	wlBuffer *client.Buffer
	data     []byte // mmapped backing store, len == stride*height

	released  bool
	retired   bool
	destroyed bool
}

func (b *shmBuffer) retire() {
	b.retired = true
	if b.released {
		b.destroy()
	}
}

func (b *shmBuffer) onRelease() {
	b.released = true
	if b.retired {
		b.destroy()
	}
}

// destroy releases the wl_buffer and the mapping. It is idempotent.
func (b *shmBuffer) destroy() {
	if b.destroyed {
		return
	}
	b.destroyed = true
	// Best-effort: the connection may already be gone during shutdown.
	_ = b.wlBuffer.Destroy()
	_ = unix.Munmap(b.data)
	b.data = nil
}

// createShmBuffer allocates a width×height XRGB8888/ARGB8888 buffer
// from the wl_shm pool and returns it ready to be painted into via
// its data field.
func (a *app) createShmBuffer(width, height int32) (*shmBuffer, error) {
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

	pool, err := a.shm.CreatePool(fd, int32(size))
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

	wlBuffer, err := pool.CreateBuffer(0, width, height, stride, uint32(a.format))
	if err != nil {
		unix.Munmap(data)
		return nil, fmt.Errorf("create shm buffer: %w", err)
	}
	// A created buffer keeps the pool alive on the server side, so
	// the pool itself can be destroyed as soon as the buffer exists.
	_ = pool.Destroy()

	buffer := &shmBuffer{wlBuffer: wlBuffer, data: data}
	wlBuffer.SetReleaseHandler(func(client.BufferReleaseEvent) {
		buffer.onRelease()
	})
	return buffer, nil
}
