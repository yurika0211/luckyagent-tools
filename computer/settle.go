package computer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"os"
	"time"
)

func discardCapture(obs Observation) {
	if obs.CleanupFile && obs.FilePath != "" {
		_ = os.Remove(obs.FilePath)
	}
}

// Fingerprint PNG image chunks only: capture timestamps and text metadata do
// not represent a visual change. This avoids decoding millions of pixels merely
// to decide whether another wait is necessary.
func screenshotFingerprint(obs Observation) ([32]byte, error) {
	var reader io.Reader = bytes.NewReader(obs.ImageData)
	if len(obs.ImageData) == 0 {
		f, err := os.Open(obs.FilePath)
		if err != nil {
			return [32]byte{}, err
		}
		defer f.Close()
		reader = f
	}
	h := sha256.New()
	var header [8]byte
	n, err := io.ReadFull(reader, header[:])
	if err != nil || string(header[:]) != "\x89PNG\r\n\x1a\n" {
		_, _ = h.Write(header[:n])
		if _, err := io.Copy(h, reader); err != nil {
			return [32]byte{}, err
		}
	} else {
		for {
			if _, err := io.ReadFull(reader, header[:]); err != nil {
				return [32]byte{}, err
			}
			length, kind := int64(binary.BigEndian.Uint32(header[:4])), string(header[4:])
			var dst io.Writer = io.Discard
			if kind == "IHDR" || kind == "PLTE" || kind == "tRNS" || kind == "IDAT" {
				dst = h
				_, _ = h.Write(header[:])
			}
			if _, err := io.CopyN(dst, reader, length); err != nil {
				return [32]byte{}, err
			}
			if _, err := io.CopyN(io.Discard, reader, 4); err != nil {
				return [32]byte{}, err
			}
			if kind == "IEND" {
				break
			}
		}
	}
	var result [32]byte
	copy(result[:], h.Sum(nil))
	return result, nil
}

func (m *Manager) captureSettled(ctx context.Context, target Target, settle bool) (Observation, error) {
	if !settle || m.config.Settle <= 0 {
		return m.backend.Capture(ctx, target)
	}
	if m.config.SettleMode == "fixed" {
		if err := waitContext(ctx, m.config.Settle); err != nil {
			return Observation{}, err
		}
		return m.backend.Capture(ctx, target)
	}
	deadline := time.Now().Add(m.config.Settle)
	current, err := m.backend.Capture(ctx, target)
	if err != nil {
		return Observation{}, err
	}
	previous, err := screenshotFingerprint(current)
	if err != nil {
		discardCapture(current)
		return Observation{}, err
	}
	interval := min(80*time.Millisecond, m.config.Settle/3)
	interval = max(time.Millisecond, interval)
	stable := 0
	var prevSmall []byte // lazy grayscale fingerprint of `current`; only built on the dynamic path
	for time.Now().Before(deadline) {
		if err := waitContext(ctx, min(interval, time.Until(deadline))); err != nil {
			discardCapture(current)
			return Observation{}, err
		}
		if !time.Now().Before(deadline) {
			break
		}
		next, err := m.backend.Capture(ctx, target)
		if err != nil {
			discardCapture(current)
			return Observation{}, err
		}
		nextHash, err := screenshotFingerprint(next)
		if err != nil {
			discardCapture(current)
			discardCapture(next)
			return Observation{}, err
		}
		geomEqual := current.OriginX == next.OriginX && current.OriginY == next.OriginY && current.WindowID == next.WindowID && current.ActiveWindow == next.ActiveWindow
		unchanged := previous == nextHash && geomEqual
		// The exact fingerprints disagree but the geometry matches: decide
		// whether the change is only localized motion (blinking cursor, ticking
		// clock) rather than a real repaint. Static pages take the exact path
		// above and never reach this decode, so they pay nothing for the
		// tolerance (#616).
		var nextSmall []byte
		if !unchanged && geomEqual {
			if prevSmall == nil {
				prevSmall, _ = downsampleGray(current)
			}
			if small, derr := downsampleGray(next); derr == nil {
				nextSmall = small
				if grayFramesStable(prevSmall, small) {
					unchanged = true
				}
			}
		}
		discardCapture(current)
		current, previous = next, nextHash
		switch {
		case nextSmall != nil:
			prevSmall = nextSmall // tolerance path decoded `next`
		case !unchanged:
			prevSmall = nil // geometry changed; the stale fingerprint is meaningless
		} // exact-match path keeps prevSmall: identical IDAT means an identical frame
		if unchanged {
			stable++
		} else {
			stable = 0
		}
		if stable >= 2 {
			current.Stable = true
			return current, nil
		}
	}
	// The window elapsed without the screen going quiet: continuous animation.
	current.SettleTimedOut = true
	return current, nil
}

const (
	settleGridSize  = 64 // downsample to a 64x64 grid before comparing
	settleGrayDelta = 16 // per-cell 8-bit intensity change that counts as different
	// settleDiffRatio is the fraction of changed cells tolerated before two
	// frames are considered genuinely different. 0.5% of a 64x64 grid is ~20
	// cells: enough to absorb a cursor/clock but far below a video repaint.
	settleDiffRatio = 0.005
)

// downsampleGray decodes a capture and averages it into a settleGridSize square
// of 8-bit grayscale luma. Localized motion perturbs only a handful of cells, so
// a tolerant comparison of two of these fingerprints treats such frames as
// stable while a large repaint still differs across most cells.
func downsampleGray(obs Observation) ([]byte, error) {
	var reader io.Reader = bytes.NewReader(obs.ImageData)
	if len(obs.ImageData) == 0 {
		f, err := os.Open(obs.FilePath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		reader = f
	}
	src, _, err := image.Decode(reader)
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, errors.New("computer: empty frame for settle fingerprint")
	}
	out := make([]byte, settleGridSize*settleGridSize)
	for gy := 0; gy < settleGridSize; gy++ {
		y0, y1 := b.Min.Y+gy*b.Dy()/settleGridSize, b.Min.Y+(gy+1)*b.Dy()/settleGridSize
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for gx := 0; gx < settleGridSize; gx++ {
			x0, x1 := b.Min.X+gx*b.Dx()/settleGridSize, b.Min.X+(gx+1)*b.Dx()/settleGridSize
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var sum, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, bl, _ := src.At(sx, sy).RGBA()
					// Rec. 601 luma on 16-bit channels, reduced to 8-bit.
					sum += ((299*uint64(r) + 587*uint64(g) + 114*uint64(bl)) / 1000) >> 8
					n++
				}
			}
			if n > 0 {
				out[gy*settleGridSize+gx] = byte(sum / n)
			}
		}
	}
	return out, nil
}

// grayFramesStable reports whether two grayscale fingerprints differ in only a
// small fraction of cells, i.e. the visible change is localized noise.
func grayFramesStable(a, b []byte) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	changed := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		if d > settleGrayDelta {
			changed++
		}
	}
	return float64(changed)/float64(len(a)) <= settleDiffRatio
}
