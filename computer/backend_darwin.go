//go:build darwin

package computer

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
)

// DarwinBackend drives macOS through a resident Swift helper: ScreenCaptureKit
// for capture, CGEvent for input, and the Accessibility (AX) API for the
// component tree and native element actions (#621). Keeping the work in a Swift
// child process keeps this Go package free of cgo and cross-compilable.
type DarwinBackend struct {
	helper *swiftBridge
}

func NewDarwinBackend() (Backend, error) {
	return &DarwinBackend{helper: newSwiftBridge()}, nil
}

func (b *DarwinBackend) Name() string { return "darwin" }

func (b *DarwinBackend) Capabilities(ctx context.Context) (Capabilities, error) {
	var perm struct {
		ScreenRecording bool `json:"screen_recording"`
		Accessibility   bool `json:"accessibility"`
	}
	caps := Capabilities{ScaleFactor: 1}
	if err := b.helper.call(ctx, map[string]any{"op": "capabilities"}, &perm); err != nil {
		caps.BackendDetail = "macOS helper unavailable (install Xcode command line tools): " + err.Error()
		return caps, nil
	}
	// Capture needs Screen Recording consent; input and AX actions need the app
	// to be trusted for Accessibility. Report only what the grants allow so the
	// agent sees an honest capability set rather than failing mid-action.
	caps.Capture = perm.ScreenRecording
	caps.WindowCapture = perm.ScreenRecording
	caps.MultiDisplay = perm.ScreenRecording
	caps.Click = perm.Accessibility
	caps.DoubleClick = perm.Accessibility
	caps.Move = perm.Accessibility
	caps.Drag = perm.Accessibility
	caps.TypeText = perm.Accessibility
	caps.Keypress = perm.Accessibility
	caps.Scroll = perm.Accessibility
	caps.Accessibility = perm.Accessibility

	var missing []string
	if !perm.ScreenRecording {
		missing = append(missing, "Screen Recording")
	}
	if !perm.Accessibility {
		missing = append(missing, "Accessibility")
	}
	caps.BackendDetail = "ScreenCaptureKit + CGEvent + AX API via Swift helper"
	if len(missing) > 0 {
		caps.BackendDetail += "; grant in System Settings > Privacy & Security: " + strings.Join(missing, ", ")
	}
	return caps, nil
}

func (b *DarwinBackend) Capture(ctx context.Context, target Target) (Observation, error) {
	var resp struct {
		Width        int     `json:"width"`
		Height       int     `json:"height"`
		Scale        float64 `json:"scale"`
		ActiveWindow string  `json:"active_window"`
		DisplayID    string  `json:"display_id"`
		WindowBounds Rect    `json:"window_bounds"`
		ImageBase64  string  `json:"image_base64"`
	}
	if err := b.helper.call(ctx, map[string]any{"op": "capture", "window": target.Window, "display_id": target.DisplayID}, &resp); err != nil {
		return Observation{}, err
	}
	data, err := base64.StdEncoding.DecodeString(resp.ImageBase64)
	if err != nil {
		return Observation{}, fmt.Errorf("computer: decode macOS screenshot: %w", err)
	}
	scale := resp.Scale
	if scale <= 0 {
		scale = 1
	}
	return Observation{
		ImageData:     data,
		MimeType:      "image/png",
		Width:         resp.Width,
		Height:        resp.Height,
		ScaleFactor:   scale,
		DisplayID:     resp.DisplayID,
		ActiveWindow:  resp.ActiveWindow,
		WindowBounds:  resp.WindowBounds,
		CaptureBounds: Rect{Width: resp.Width, Height: resp.Height},
	}, nil
}

// Accessibility returns the focused application's AX tree in native AX vocabulary
// (AXButton, AXTextField, ...); Manager normalizes it to the contract (#621).
func (b *DarwinBackend) Accessibility(ctx context.Context, target Target) (AccessibilityTree, error) {
	var tree AccessibilityTree
	err := b.helper.call(ctx, map[string]any{"op": "observe", "window": target.Window}, &tree)
	return tree, err
}

func (b *DarwinBackend) Perform(ctx context.Context, action Action) error {
	if err := action.Validate(); err != nil {
		return err
	}
	if action.Kind == ActionInvoke || action.Kind == ActionSetText || action.Kind == ActionFocus {
		// Native AX element action; on failure Manager falls back to a
		// bounds-center coordinate action (#621).
		return b.helper.call(ctx, map[string]any{
			"op":             "act",
			"element_id":     action.ElementID,
			"kind":           string(action.Kind),
			"element_action": action.ElementAction,
			"text":           action.Text,
		}, nil)
	}
	return b.helper.call(ctx, map[string]any{
		"op":          "perform",
		"kind":        string(action.Kind),
		"x":           action.X,
		"y":           action.Y,
		"end_x":       action.EndX,
		"end_y":       action.EndY,
		"delta_x":     action.DeltaX,
		"delta_y":     action.DeltaY,
		"button":      action.buttonOrDefault(),
		"click_count": action.ClickCount,
		"duration_ms": action.DurationMS,
		"text":        action.Text,
		"keys":        action.Keys,
	}, nil)
}

func (b *DarwinBackend) Close() error {
	if b.helper != nil {
		return b.helper.Close()
	}
	return nil
}
