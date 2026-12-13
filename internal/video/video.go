// Package video probes and decodes video files by running the
// user's system ffmpeg as a subprocess. walp stays pure Go and
// ships no media codecs itself; ffmpeg (and ffprobe for probing)
// are runtime dependencies required only for video wallpapers.
//
// Decoded frames are raw BGRA pixels (B,G,R,A per pixel), which is
// exactly the memory layout of the little-endian XRGB8888/ARGB8888
// wl_shm formats walp paints into, so a frame can usually be copied
// straight into a surface buffer.
package video

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Info describes a probed video stream.
type Info struct {
	Width    int
	Height   int
	FPS      float64 // source frame rate; 0 if unknown
	Duration float64 // seconds; 0 if unknown
}

// MaxFPS caps the decode rate regardless of the source rate, so a
// 60 fps clip does not burn CPU on a 30 fps wallpaper. Wallpaper
// playback above 30 fps buys little visually.
const MaxFPS = 30

// FFmpegPath returns the ffmpeg executable, or the error the caller
// should report when video support is unavailable.
func FFmpegPath() (string, error) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("video wallpaper requires ffmpeg in PATH: %w", err)
	}
	return path, nil
}

// FFprobePath is FFmpegPath for ffprobe, needed to validate a video
// before connecting to the compositor.
func FFprobePath() (string, error) {
	path, err := exec.LookPath("ffprobe")
	if err != nil {
		return "", fmt.Errorf("video wallpaper requires ffprobe in PATH: %w", err)
	}
	return path, nil
}

// Probe runs ffprobe on path and returns the first video stream's
// properties. It fails for missing files and files without a video
// stream, so callers can validate input before connecting.
func Probe(path string) (*Info, error) {
	ffprobe, err := FFprobePath()
	if err != nil {
		return nil, err
	}
	out, err := exec.Command(ffprobe,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height,avg_frame_rate,r_frame_rate,duration",
		"-show_entries", "format=duration",
		"-of", "json", path,
	).Output()
	if err != nil {
		return nil, fmt.Errorf("probe video %q: %w", path, err)
	}
	info, err := parseProbe(out)
	if err != nil {
		return nil, fmt.Errorf("probe video %q: %w", path, err)
	}
	return info, nil
}

type probeOutput struct {
	Streams []struct {
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		AvgFrameRate string `json:"avg_frame_rate"`
		RFrameRate   string `json:"r_frame_rate"`
		Duration     string `json:"duration"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func parseProbe(out []byte) (*Info, error) {
	var p probeOutput
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, err
	}
	if len(p.Streams) == 0 {
		return nil, fmt.Errorf("no video stream found")
	}
	s := p.Streams[0]
	if s.Width <= 0 || s.Height <= 0 {
		return nil, fmt.Errorf("video stream reports invalid size %dx%d", s.Width, s.Height)
	}
	info := &Info{
		Width:  s.Width,
		Height: s.Height,
		FPS:    parseRate(s.AvgFrameRate),
	}
	if info.FPS <= 0 {
		info.FPS = parseRate(s.RFrameRate)
	}
	info.Duration = parseDuration(s.Duration)
	if info.Duration <= 0 {
		info.Duration = parseDuration(p.Format.Duration)
	}
	return info, nil
}

// parseRate parses an ffprobe frame rate ("30000/1001", "24/1", or a
// plain number) into frames per second.
func parseRate(s string) float64 {
	if s == "" {
		return 0
	}
	num, den, found := strings.Cut(s, "/")
	n, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil {
		return 0
	}
	if !found {
		return n
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(den), 64)
	if err != nil || d == 0 {
		return 0
	}
	return n / d
}

func parseDuration(s string) float64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return f
}

// DecodeFPS returns the frame rate to decode at: the source rate
// capped at MaxFPS, defaulting to MaxFPS when unknown.
func (info *Info) DecodeFPS() int {
	fps := int(info.FPS + 0.5)
	if fps <= 0 || fps > MaxFPS {
		return MaxFPS
	}
	return fps
}
