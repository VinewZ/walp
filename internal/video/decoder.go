package video

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Frame is one decoded video frame sized Width×Height, Pix holding
// width*height*4 BGRA bytes.
type Frame struct {
	Pix    []byte
	Width  int
	Height int
}

// Decoder streams frames from an ffmpeg subprocess.
//
// A dedicated goroutine reads fixed-size raw frames from ffmpeg's
// stdout pipe and publishes the newest one into a slot (Latest).
// Only the newest frame is kept: when the consumer is slow, stale
// frames are overwritten rather than queued, so latency never
// builds up and at most a small ring of frame buffers is retained.
//
// Pause stops the reader from consuming the pipe. ffmpeg then
// blocks on its own stdout write, so decode work stops (CPU ~0)
// while the process and its internal buffers stay resident — the
// cheap, seamless tier of hidden-desktop handling, mirroring
// mpvpaper's auto-pause.
type Decoder struct {
	cmd    *exec.Cmd
	ctx    context.Context
	out    io.ReadCloser
	cancel context.CancelFunc
	done   chan struct{} // closed when ffmpeg has been waited on

	width, height int
	fps           int

	paused atomic.Bool

	mu        sync.Mutex
	frame     *Frame // newest published frame
	version   uint64 // increments per published frame
	frames    uint64 // total frames published (playback position)
	buffers   [][]byte
	nextBuf   int
	err       error
	closeOnce sync.Once
}

// Start launches ffmpeg decoding path, scaled/cropped to cover
// width×height (the largest output buffer size) at fps frames per
// second, looping the input forever. startPos (seconds, 0 = from
// the beginning) is used when restarting a decoder after a resize.
func Start(path string, width, height, fps int, startPos float64) (*Decoder, error) {
	ffmpeg, err := FFmpegPath()
	if err != nil {
		return nil, err
	}
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid decode size %dx%d", width, height)
	}
	if fps <= 0 {
		fps = MaxFPS
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Single-threaded decode/filter: realtime 1080p needs little
	// more, and extra ffmpeg threads mostly add resident buffers.
	args := []string{"-hide_banner", "-loglevel", "error", "-stream_loop", "-1", "-threads", "1", "-filter_threads", "1"}
	if startPos > 0 {
		// Input seeking is fast (keyframe seek); precision beyond a
		// keyframe does not matter for a looping wallpaper.
		args = append(args, "-ss", strconv.FormatFloat(startPos, 'f', 3, 64))
	}
	// Cover-crop in ffmpeg (force_original_aspect_ratio=increase
	// then center-crop) so walp never has to scale the common case.
	vf := fmt.Sprintf("fps=%d,scale=%d:%d:force_original_aspect_ratio=increase,crop=%d:%d",
		fps, width, height, width, height)
	args = append(args,
		"-i", path,
		"-an",
		"-vf", vf,
		"-f", "rawvideo",
		"-pix_fmt", "bgra",
		"pipe:1",
	)

	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	stderr := &cappedBuffer{limit: 8192}
	cmd.Stderr = stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}

	d := &Decoder{
		cmd:    cmd,
		ctx:    ctx,
		out:    stdout,
		cancel: cancel,
		done:   make(chan struct{}),
		width:  width,
		height: height,
		fps:    fps,
	}
	go d.wait(stderr)
	go d.readLoop()
	return d, nil
}

// Width and Height report the decode size frames are produced at.
func (d *Decoder) Width() int  { return d.width }
func (d *Decoder) Height() int { return d.height }

// FPS reports the decode frame rate.
func (d *Decoder) FPS() int { return d.fps }

// Latest returns the newest published frame and its version
// counter. ok is false when no frame has been produced yet (or the
// slot was cleared by Pause). The returned Pix slice is owned by
// the decoder's ring and is overwritten after a few more frames;
// callers must finish with it promptly (painting does).
func (d *Decoder) Latest() (frame *Frame, version uint64, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.frame == nil {
		return nil, d.version, false
	}
	return d.frame, d.version, true
}

// FramesRead returns the total number of frames published so far,
// used to derive the playback position for a decoder restart.
func (d *Decoder) FramesRead() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.frames
}

// Position returns the playback position in seconds implied by
// FramesRead at the decode frame rate.
func (d *Decoder) Position() float64 {
	return float64(d.FramesRead()) / float64(d.fps)
}

// Err returns the first fatal decode error, if any.
func (d *Decoder) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// SetPaused pauses or resumes reading from ffmpeg. Pausing also
// unpublishes and releases the retained frame buffers so a hidden
// desktop does not keep ~3 frames (tens of MB at 4K) resident in
// walp; the freed heap is returned to the OS by the caller.
func (d *Decoder) SetPaused(paused bool) {
	d.paused.Store(paused)
	if paused {
		d.mu.Lock()
		d.frame = nil
		d.mu.Unlock()
	}
}

// Close kills the ffmpeg process and waits for it to be reaped.
func (d *Decoder) Close() {
	d.closeOnce.Do(func() {
		d.cancel()
	})
	<-d.done
}

func (d *Decoder) wait(stderr *cappedBuffer) {
	defer close(d.done)
	err := d.cmd.Wait()
	if err == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return
	}
	if ctxErr := d.ctx.Err(); ctxErr != nil {
		d.err = ctxErr // deliberate shutdown, not a failure
		return
	}
	if msg := bytes.TrimSpace(stderr.Bytes()); len(msg) > 0 {
		d.err = fmt.Errorf("ffmpeg: %s", msg)
	} else {
		d.err = fmt.Errorf("ffmpeg exited: %w", err)
	}
}

const frameRingSize = 3 // buffers rotating through the slot

func (d *Decoder) readLoop() {
	frameSize := d.width * d.height * 4
	interval := time.Second / time.Duration(d.fps)
	var paceBase time.Time
	var paceCount int // frames read since paceBase was set
	for {
		if d.paused.Load() {
			paceBase = time.Time{}
			// Release retained buffers while paused; they are
			// reallocated lazily on resume. ffmpeg stays blocked
			// on its pipe write in the meantime.
			d.mu.Lock()
			d.buffers = nil
			d.mu.Unlock()
			for d.paused.Load() {
				if d.ctx.Err() != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			continue
		}

		// Pace reads to realtime: without this the reader drains
		// the pipe as fast as ffmpeg can decode, free-running the
		// whole clip (191% CPU and hundreds of MB/s through the
		// pipe in testing). Sleeping here leaves ffmpeg blocked
		// on its pipe write between frames — decode on demand.
		if paceBase.IsZero() {
			paceBase = time.Now()
			paceCount = 0
		}
		due := paceBase.Add(time.Duration(paceCount) * interval)
		for wait := time.Until(due); wait > 0; wait = time.Until(due) {
			time.Sleep(wait)
			if d.paused.Load() {
				break
			}
		}
		if d.paused.Load() {
			continue
		}
		paceCount++

		d.mu.Lock()
		if d.buffers == nil {
			d.buffers = make([][]byte, frameRingSize)
			d.nextBuf = 0
		}
		buf := d.buffers[d.nextBuf]
		if buf == nil {
			buf = make([]byte, frameSize)
			d.buffers[d.nextBuf] = buf
		}
		d.nextBuf = (d.nextBuf + 1) % frameRingSize
		d.mu.Unlock()

		if _, err := io.ReadFull(d.out, buf); err != nil {
			d.mu.Lock()
			if d.err == nil && d.ctx.Err() == nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					d.err = fmt.Errorf("ffmpeg ended the video stream early: %w", err)
				} else {
					d.err = fmt.Errorf("read video frame: %w", err)
				}
			}
			d.mu.Unlock()
			return
		}

		if d.paused.Load() {
			continue // read raced with Pause; drop the frame
		}
		d.mu.Lock()
		d.frame = &Frame{Pix: buf, Width: d.width, Height: d.height}
		d.version++
		d.frames++
		d.mu.Unlock()
	}
}

// cappedBuffer is a concurrency-safe stderr sink that keeps at most
// limit bytes (the tail of ffmpeg's error output) so a chatty or
// stuck ffmpeg can neither block on a full pipe nor grow memory.
type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.limit - c.buf.Len()
	if room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, c.buf.Len())
	copy(out, c.buf.Bytes())
	return out
}
