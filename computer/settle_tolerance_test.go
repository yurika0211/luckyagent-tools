package computer

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"path/filepath"
	"testing"
	"time"
)

// solidFrame returns a filled grayscale frame for settle fingerprint tests.
func solidFrame(t *testing.T, w, h int, lum uint8) Observation {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{lum, lum, lum, 0xff}}, image.Point{}, draw.Src)
	return pngFrame(t, img)
}

// withCursor returns a copy of a solid frame with a small dark block, standing
// in for a blinking text cursor: a localized change the tolerance must absorb.
func withCursor(t *testing.T, w, h int, lum uint8) Observation {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{lum, lum, lum, 0xff}}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(4, 4, 6, 12), &image.Uniform{color.RGBA{0, 0, 0, 0xff}}, image.Point{}, draw.Src)
	return pngFrame(t, img)
}

func TestGrayFramesStableTolerance(t *testing.T) {
	base := solidFrame(t, 200, 200, 200)
	cursor := withCursor(t, 200, 200, 200)
	inverted := solidFrame(t, 200, 200, 10)

	baseFP, err := downsampleGray(base)
	if err != nil {
		t.Fatalf("downsampleGray base: %v", err)
	}
	cursorFP, err := downsampleGray(cursor)
	if err != nil {
		t.Fatalf("downsampleGray cursor: %v", err)
	}
	invFP, err := downsampleGray(inverted)
	if err != nil {
		t.Fatalf("downsampleGray inverted: %v", err)
	}
	if len(baseFP) != settleGridSize*settleGridSize {
		t.Fatalf("fingerprint len = %d, want %d", len(baseFP), settleGridSize*settleGridSize)
	}
	if !grayFramesStable(baseFP, baseFP) {
		t.Fatal("identical frames must be stable")
	}
	if !grayFramesStable(baseFP, cursorFP) {
		t.Fatal("a tiny cursor block should be within tolerance")
	}
	if grayFramesStable(baseFP, invFP) {
		t.Fatal("a full-frame luminance flip must not be stable")
	}
}

// cyclingBackend returns captures from a repeating sequence so successive settle
// captures differ, modeling animation or a blinking cursor.
type cyclingBackend struct {
	fakeBackend
	frames []Observation
}

func (b *cyclingBackend) Capture(context.Context, Target) (Observation, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.frames[b.captures%len(b.frames)]
	b.captures++
	return f, nil
}

func newSettleManager(t *testing.T, b Backend) *Manager {
	t.Helper()
	m, err := NewManager(b, WithStorageDir(filepath.Join(t.TempDir(), "frames")), WithSettleDelay(300*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func settleAfterClick(t *testing.T, m *Manager) Observation {
	t.Helper()
	ctx := context.Background()
	obs, err := m.Observe(ctx, "s", ObserveRequest{})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	obs, err = m.Step(ctx, "s", Action{Kind: ActionClick, FrameID: obs.FrameID, X: 0, Y: 0})
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	return obs
}

func TestAdaptiveSettleStableOnCursorBlink(t *testing.T) {
	// A blinking cursor over an otherwise static screen must settle as stable,
	// well before the deadline, rather than spinning until timeout (#616).
	b := &cyclingBackend{frames: []Observation{solidFrame(t, 200, 200, 200), withCursor(t, 200, 200, 200)}}
	obs := settleAfterClick(t, newSettleManager(t, b))
	if !obs.Stable || obs.SettleTimedOut {
		t.Fatalf("cursor blink should settle stable: stable=%v timedOut=%v", obs.Stable, obs.SettleTimedOut)
	}
}

func TestAdaptiveSettleTimesOutOnAnimation(t *testing.T) {
	// Continuous full-frame animation never goes quiet: settle must exit at the
	// deadline and flag SettleTimedOut so the hint fires instead of hanging.
	b := &cyclingBackend{frames: []Observation{solidFrame(t, 200, 200, 240), solidFrame(t, 200, 200, 10)}}
	obs := settleAfterClick(t, newSettleManager(t, b))
	if obs.Stable || !obs.SettleTimedOut {
		t.Fatalf("animation should time out: stable=%v timedOut=%v", obs.Stable, obs.SettleTimedOut)
	}
}
