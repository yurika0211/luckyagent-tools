package computer

import "time"

// Rect is a screen/window rectangle in physical pixels.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Target scopes an observation. Empty Target means the active/root display.
type Target struct {
	DisplayID string `json:"display_id,omitempty"`
	Window    string `json:"window,omitempty"`
	// Region is relative to the selected window/display, before downscaling.
	Region *Rect `json:"region,omitempty"`
	// MaxWidth asks a backend that can scale during capture to do so. Zero
	// keeps the backend's full frame. The delivered image stays the coordinate
	// space used for later pointer actions.
	MaxWidth int `json:"max_width,omitempty"`
}

type ObserveRequest struct {
	Target Target
	Wait   time.Duration
	Format string // image (default), tree, or both
}

// ActionExecution records the backend-visible outcome of one action. It is
// attached to the post-action observation so callers can distinguish a missing
// act call, a rejected act call, and an executed action that did not produce
// the expected UI change.
type ActionExecution struct {
	RequestID          string     `json:"request_id"`
	Index              int        `json:"index"`
	Kind               ActionKind `json:"kind"`
	StartedAt          time.Time  `json:"started_at"`
	CompletedAt        time.Time  `json:"completed_at"`
	DurationMS         int64      `json:"duration_ms"`
	InputX             int        `json:"input_x,omitempty"`
	InputY             int        `json:"input_y,omitempty"`
	InputEndX          int        `json:"input_end_x,omitempty"`
	InputEndY          int        `json:"input_end_y,omitempty"`
	BackendX           int        `json:"backend_x,omitempty"`
	BackendY           int        `json:"backend_y,omitempty"`
	BackendEndX        int        `json:"backend_end_x,omitempty"`
	BackendEndY        int        `json:"backend_end_y,omitempty"`
	ActiveWindowBefore string     `json:"active_window_before,omitempty"`
	ActiveWindowAfter  string     `json:"active_window_after,omitempty"`
	CursorBeforeX      int        `json:"cursor_before_x,omitempty"`
	CursorBeforeY      int        `json:"cursor_before_y,omitempty"`
	CursorAfterX       int        `json:"cursor_after_x,omitempty"`
	CursorAfterY       int        `json:"cursor_after_y,omitempty"`
	Completed          bool       `json:"completed"`
	// FellBackToCoordinates reports that the native element action failed and the
	// Manager reached the target by clicking/typing at its accessibility bounds
	// center instead (#621).
	FellBackToCoordinates bool   `json:"fell_back_to_coordinates,omitempty"`
	Error                 string `json:"error,omitempty"`
}

// Observation is a persisted visual frame returned by a backend.
// After Manager processing, Width and Height describe the delivered image and
// ScaleFactor includes any downscaling. Actions use the delivered image's pixels;
// Manager maps them back to the original capture before calling the backend.
// ImageData is accepted by test and in-process backends; normal backends should
// set FilePath so large image bytes never enter an agent message.
type Observation struct {
	FrameID      string    `json:"frame_id"`
	CapturedAt   time.Time `json:"captured_at"`
	FilePath     string    `json:"file_path,omitempty"`
	MimeType     string    `json:"mime_type,omitempty"`
	Width        int       `json:"width,omitempty"`
	Height       int       `json:"height,omitempty"`
	ScaleFactor  float64   `json:"scale_factor,omitempty"`
	DisplayID    string    `json:"display_id,omitempty"`
	ActiveWindow string    `json:"active_window,omitempty"`
	WindowBounds Rect      `json:"window_bounds,omitempty"`
	// CaptureBounds describes the backend frame before region selection/resizing.
	CaptureBounds Rect               `json:"capture_bounds"`
	SHA256        string             `json:"sha256,omitempty"`
	ImageData     []byte             `json:"-"`
	CleanupFile   bool               `json:"-"`
	OriginX       int                `json:"origin_x,omitempty"`
	OriginY       int                `json:"origin_y,omitempty"`
	CursorX       int                `json:"cursor_x,omitempty"`
	CursorY       int                `json:"cursor_y,omitempty"`
	CursorVisible bool               `json:"cursor_visible,omitempty"`
	WindowID      string             `json:"window_id,omitempty"`
	Accessibility *AccessibilityTree `json:"accessibility,omitempty"`
	Stable        bool               `json:"stable,omitempty"`
	// SettleTimedOut reports that adaptive settle ran its full window without the
	// screen going quiet (continuous animation/video). Downstream callers use it
	// to surface an actionable "screen still changing" hint instead of silently
	// returning Stable=false, which is also the state when settle never ran.
	SettleTimedOut bool              `json:"settle_timed_out,omitempty"`
	ActionResults  []ActionExecution `json:"action_results,omitempty"`
	// Unchanged reports that the post-action image matches the image the action
	// was aimed at. The new frame is still captured and persisted; callers can
	// avoid sending that duplicate image back to the model.
	Unchanged bool `json:"unchanged,omitempty"`

	// Original capture dimensions, retained by Manager for action mapping when
	// the delivered screenshot has been downscaled. Zero means no transform.
	sourceWidth  int
	sourceHeight int
	windowScoped bool
}
