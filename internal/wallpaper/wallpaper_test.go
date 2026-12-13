package wallpaper

import (
	"os"
	"path/filepath"
	"testing"

	foreigntoplevel "github.com/vcaesar/go-wayland/wlr/foreign-toplevel-management-v1"
)

func TestForeignHiddenRecompute(t *testing.T) {
	a := &app{
		outputs: map[uint32]*output{
			1: {globalName: 1},
			2: {globalName: 2},
		},
		toplevels: make(map[*foreigntoplevel.ForeignToplevelHandle]*toplevelState),
	}
	h1 := &foreigntoplevel.ForeignToplevelHandle{}
	h2 := &foreigntoplevel.ForeignToplevelHandle{}
	a.toplevels[h1] = &toplevelState{outputs: map[uint32]bool{1: true}, fullscreen: true}
	a.toplevels[h2] = &toplevelState{outputs: map[uint32]bool{2: true}}

	a.recomputeForeignHidden()
	if a.foreignHidden.Load() {
		t.Fatal("one of two outputs blocked: foreignHidden = true, want false")
	}

	// Maximized on the second output blocks it too.
	a.toplevels[h2].maximized = true
	a.recomputeForeignHidden()
	if !a.foreignHidden.Load() {
		t.Fatal("both outputs blocked: foreignHidden = false, want true")
	}
	if !a.paused.Load() {
		t.Fatal("both outputs blocked: paused = false, want true")
	}

	// Window on output 1 un-fullscreens: desktop visible again.
	a.toplevels[h1].fullscreen = false
	a.recomputeForeignHidden()
	if a.foreignHidden.Load() || a.paused.Load() {
		t.Fatal("one output freed: want foreignHidden=false and paused=false")
	}

	// Closed handles are removed from tracking entirely.
	delete(a.toplevels, h2)
	a.toplevels[h1].fullscreen = true
	a.recomputeForeignHidden()
	if a.foreignHidden.Load() {
		t.Fatal("remaining handle covers only output 1: foreignHidden = true, want false")
	}
}

func TestStateHas(t *testing.T) {
	// Packed little-endian uint32s: maximized(0), activated(2).
	state := []byte{0, 0, 0, 0, 2, 0, 0, 0}
	if !stateHas(state, 0) || !stateHas(state, 2) {
		t.Error("stateHas should find 0 and 2")
	}
	if stateHas(state, 3) {
		t.Error("stateHas should not find 3 (fullscreen)")
	}
	if stateHas([]byte{1, 2}, 1) {
		t.Error("truncated state: want false")
	}
}

func TestASCIIColsFromEnv(t *testing.T) {
	tests := []struct {
		val     string
		set     bool
		want    int
		wantErr bool
	}{
		{set: false, want: 0},
		{val: "", set: true, want: 0},
		{val: "0", set: true, want: 0},
		{val: "1", set: true, want: DefaultASCIICols},
		{val: "160", set: true, want: 160},
		{val: "20", set: true, want: 20},
		{val: "1000", set: true, want: 1000},
		{val: "19", set: true, wantErr: true},
		{val: "1001", set: true, wantErr: true},
		{val: "abc", set: true, wantErr: true},
		{val: "-5", set: true, wantErr: true},
	}
	for _, tt := range tests {
		if tt.set {
			t.Setenv("WALP_ASCII", tt.val)
		} else {
			if err := os.Unsetenv("WALP_ASCII"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := asciiColsFromEnv()
		if tt.wantErr && err == nil {
			t.Errorf("WALP_ASCII=%q: err = nil, want error", tt.val)
		}
		if !tt.wantErr && (err != nil || got != tt.want) {
			t.Errorf("WALP_ASCII=%q: got %d, err %v; want %d, nil", tt.val, got, err, tt.want)
		}
	}
}

func TestClassify(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pngMagic := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	jpegMagic := []byte{0xff, 0xd8, 0xff, 0xe0}
	ftyp := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p'}

	tests := []struct {
		name string
		path string
		want bool
	}{
		{"mp4 extension", write("a.mp4", ftyp), true},
		{"webm extension", write("a.webm", nil), true},
		{"png extension", write("a.png", pngMagic), false},
		{"jpg extension", write("a.jpg", jpegMagic), false},
		{"no extension png magic", write("noext1", pngMagic), false},
		{"no extension jpeg magic", write("noext2", jpegMagic), false},
		{"no extension video magic", write("noext3", ftyp), true},
		{"missing png", filepath.Join(dir, "missing.png"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classify(tt.path); got != tt.want {
				t.Errorf("classify(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}
