package video

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestParseProbe(t *testing.T) {
	out := []byte(`{
		"streams": [{
			"width": 1280, "height": 720,
			"avg_frame_rate": "24/1", "r_frame_rate": "24/1",
			"duration": "10.000000"
		}],
		"format": {"duration": "10.000000"}
	}`)
	info, err := parseProbe(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 1280 || info.Height != 720 {
		t.Errorf("size = %dx%d, want 1280x720", info.Width, info.Height)
	}
	if info.FPS != 24 {
		t.Errorf("fps = %v, want 24", info.FPS)
	}
	if info.Duration != 10 {
		t.Errorf("duration = %v, want 10", info.Duration)
	}
	if got := info.DecodeFPS(); got != 24 {
		t.Errorf("DecodeFPS = %d, want 24", got)
	}
}

func TestParseProbeErrors(t *testing.T) {
	if _, err := parseProbe([]byte(`{"streams": []}`)); err == nil {
		t.Error("no streams: want error, got nil")
	}
	if _, err := parseProbe([]byte(`not json`)); err == nil {
		t.Error("bad json: want error, got nil")
	}
}

func TestParseRate(t *testing.T) {
	for in, want := range map[string]float64{
		"30000/1001": 29.97,
		"24/1":       24,
		"30":         30,
		"0/0":        0,
		"":           0,
	} {
		got := parseRate(in)
		if diff := got - want; diff > 0.01 || diff < -0.01 {
			t.Errorf("parseRate(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDecodeFPSCap(t *testing.T) {
	if got := (&Info{FPS: 60}).DecodeFPS(); got != MaxFPS {
		t.Errorf("60fps source: DecodeFPS = %d, want cap %d", got, MaxFPS)
	}
	if got := (&Info{}).DecodeFPS(); got != MaxFPS {
		t.Errorf("unknown fps: DecodeFPS = %d, want default %d", got, MaxFPS)
	}
}

// TestDecoderIntegration decodes a tiny generated clip with the real
// ffmpeg and checks frame flow, pause/resume, and clean shutdown.
func TestDecoderIntegration(t *testing.T) {
	ffmpeg, err := FFmpegPath()
	if err != nil {
		t.Skipf("ffmpeg not available: %v", err)
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	gen := exec.Command(ffmpeg, "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=red:s=64x48:r=10:d=2",
		"-pix_fmt", "yuv420p", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("cannot generate test clip: %v (%s)", err, out)
	}

	const w, h = 64, 48
	dec, err := Start(path, w, h, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	waitVersion := func(want uint64, timeout time.Duration) (uint64, *Frame) {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if _, v, ok := dec.Latest(); ok && v >= want {
				f, v, _ := dec.Latest()
				return v, f
			}
			if err := dec.Err(); err != nil {
				t.Fatalf("decoder error: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for frame version %d", want)
		return 0, nil
	}

	ver, frame := waitVersion(3, 10*time.Second)
	if len(frame.Pix) != w*h*4 {
		t.Fatalf("frame pix len = %d, want %d", len(frame.Pix), w*h*4)
	}
	// Solid red in BGRA layout: B=0, G=0, R high.
	if b, g, r := frame.Pix[0], frame.Pix[1], frame.Pix[2]; b != 0 || g != 0 || r < 200 {
		t.Errorf("first pixel BGRA = (%d,%d,%d), want approx (0,0,255)", b, g, r)
	}
	if pos := dec.Position(); pos <= 0 {
		t.Errorf("position = %v, want > 0 after frames", pos)
	}

	// Pause must freeze the version counter; resume restarts flow.
	dec.SetPaused(true)
	time.Sleep(150 * time.Millisecond) // let any in-flight read settle
	if _, _, ok := dec.Latest(); ok {
		t.Error("paused decoder still publishes a frame")
	}
	verAtPause := dec.FramesRead()
	time.Sleep(400 * time.Millisecond)
	if got := dec.FramesRead(); got != verAtPause {
		t.Errorf("frames advanced while paused: %d -> %d", verAtPause, got)
	}
	dec.SetPaused(false)
	waitVersion(ver+1, 10*time.Second)

	// Missing file must surface as a decode error, not a hang.
	bad, err := Start(filepath.Join(t.TempDir(), "missing.mp4"), w, h, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	deadline := time.Now().Add(10 * time.Second)
	for bad.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if bad.Err() == nil {
		t.Error("missing input: want decoder error, got nil")
	}
}
