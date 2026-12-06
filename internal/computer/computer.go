// Package computer owns the explicitly enabled desktop capability. It does not
// share the project executor or confer desktop access on shell commands.
package computer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ccdp/internal/runtimepath"
)

const MaxImageBytes = 2 << 20

const (
	defaultWindowLimit  = 40
	maxWindowLimit      = 80
	defaultElementLimit = 60
	maxElementLimit     = 120
	minRegionPixels     = 8
)

type Rect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type Display struct {
	ID     uint32  `json:"id"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Main   bool    `json:"main,omitempty"`
}

func (d Display) SameBounds(other Display) bool {
	return d.ID == other.ID && d.X == other.X && d.Y == other.Y && d.Width == other.Width && d.Height == other.Height
}

type Status struct {
	Supported       bool      `json:"supported"`
	ScreenRecording bool      `json:"screen_recording"`
	Accessibility   bool      `json:"accessibility"`
	Display         Display   `json:"display"`
	Displays        []Display `json:"displays,omitempty"`
}

func (s Status) Check() error {
	if !s.Supported {
		return errors.New("Computer requires macOS 14 or later and a build with CGO enabled")
	}
	if !s.ScreenRecording || !s.Accessibility {
		return errors.New("Computer needs Screen Recording and Accessibility access in System Settings > Privacy & Security for the app launching ccdp. Grant access, then restart ccdp --computer-use; do not retry tools until access changes")
	}
	return nil
}

func (s Status) FindDisplay(id uint32) (Display, bool) {
	if id == 0 {
		if s.Display.Width > 0 && s.Display.Height > 0 {
			return s.Display, true
		}
		for _, d := range s.Displays {
			if d.Main {
				return d, true
			}
		}
		return Display{}, false
	}
	for _, d := range s.Displays {
		if d.ID == id {
			return d, true
		}
	}
	if s.Display.ID == id && s.Display.Width > 0 && s.Display.Height > 0 {
		return s.Display, true
	}
	return Display{}, false
}

type WindowInfo struct {
	ID       uint32 `json:"id"`
	PID      int32  `json:"pid"`
	App      string `json:"app"`
	BundleID string `json:"bundle_id,omitempty"`
	Title    string `json:"title,omitempty"`
	Bounds   Rect   `json:"bounds"`
	Active   bool   `json:"active,omitempty"`
}

type ElementInfo struct {
	Role    string    `json:"role"`
	Title   string    `json:"title,omitempty"`
	Value   string    `json:"value,omitempty"`
	Bounds  Rect      `json:"bounds"`
	Center  []float64 `json:"center,omitempty"`
	Enabled bool      `json:"enabled"`
	Focused bool      `json:"focused,omitempty"`
	InFrame bool      `json:"in_frame,omitempty"`
}

type Frame struct {
	ID         string    `json:"id"`
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	Display    Display   `json:"display"`
	Region     *Rect     `json:"region,omitempty"`
	CapturedAt time.Time `json:"captured_at"`
}

// LogicalBounds returns the global display-point rectangle covered by this frame.
func (f Frame) LogicalBounds() Rect {
	if f.Region != nil && f.Region.Width > 0 && f.Region.Height > 0 {
		return *f.Region
	}
	return Rect{X: f.Display.X, Y: f.Display.Y, Width: f.Display.Width, Height: f.Display.Height}
}

// PixelToGlobal maps a screenshot pixel coordinate to global display points.
func (f Frame) PixelToGlobal(p []float64) []float64 {
	if len(p) != 2 || f.Width <= 0 || f.Height <= 0 {
		return nil
	}
	b := f.LogicalBounds()
	return []float64{
		b.X + p[0]*b.Width/float64(f.Width),
		b.Y + p[1]*b.Height/float64(f.Height),
	}
}

// GlobalToPixel maps a global display-point coordinate into this frame's pixel space.
func (f Frame) GlobalToPixel(x, y float64) (float64, float64, bool) {
	b := f.LogicalBounds()
	if f.Width <= 0 || f.Height <= 0 || b.Width <= 0 || b.Height <= 0 {
		return 0, 0, false
	}
	px := (x - b.X) * float64(f.Width) / b.Width
	py := (y - b.Y) * float64(f.Height) / b.Height
	if px < 0 || py < 0 || px >= float64(f.Width) || py >= float64(f.Height) {
		return 0, 0, false
	}
	return math.Round(px*10) / 10, math.Round(py*10) / 10, true
}

type Action struct {
	Type         string    `json:"type"`
	Position     []float64 `json:"position,omitempty"`
	To           []float64 `json:"to,omitempty"`
	Button       string    `json:"button,omitempty"`
	Clicks       int       `json:"clicks,omitempty"`
	Modifiers    []string  `json:"modifiers,omitempty"`
	DurationMS   int       `json:"duration_ms,omitempty"`
	Text         string    `json:"text,omitempty"`
	Key          string    `json:"key,omitempty"`
	DeltaX       int       `json:"delta_x,omitempty"`
	DeltaY       int       `json:"delta_y,omitempty"`
	Milliseconds int       `json:"milliseconds,omitempty"`
}

type Request struct {
	Operation  string    `json:"operation"`
	FrameID    string    `json:"frame_id,omitempty"`
	DisplayID  uint32    `json:"display_id,omitempty"`
	Region     []float64 `json:"region,omitempty"`
	App        string    `json:"app,omitempty"`
	BundleID   string    `json:"bundle_id,omitempty"`
	PID        int32     `json:"pid,omitempty"`
	MaxResults int       `json:"max_results,omitempty"`
	Actions    []Action  `json:"actions,omitempty"`
	// Frame is supplied by the controller, never accepted from tool arguments.
	Frame *Frame `json:"frame,omitempty"`
}

type Response struct {
	Status    *Status       `json:"status,omitempty"`
	Frame     *Frame        `json:"frame,omitempty"`
	Windows   []WindowInfo  `json:"windows,omitempty"`
	Elements  []ElementInfo `json:"elements,omitempty"`
	Focused   *WindowInfo   `json:"focused,omitempty"`
	Completed int           `json:"completed"`
	Error     string        `json:"error,omitempty"`
	Image     []byte        `json:"image,omitempty"`
}

// Controller holds the latest observation and a desktop lease for one session.
// Stale frames and cancelled/uncertain actions are never replayed automatically.
type Controller struct {
	mu      sync.Mutex
	frame   *Frame
	closed  bool
	lease   *os.File
	call    func(context.Context, Request, *os.File) (Response, error)
	acquire func() (*os.File, error)
}

func NewController() *Controller { return &Controller{call: callWorker, acquire: lockDesktop} }

func (c *Controller) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.frame = nil
	if c.lease != nil {
		_ = c.lease.Close()
		c.lease = nil
	}
}

func isReadOnlyOperation(op string) bool {
	return op == "status" || op == "windows" || op == "elements"
}

func isValidOperation(op string) bool {
	switch op {
	case "status", "windows", "elements", "screenshot", "focus", "act":
		return true
	default:
		return false
	}
}

func (c *Controller) Run(ctx context.Context, req Request) (Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Response{}, errors.New("Computer session is closed")
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if req.Frame != nil {
		return Response{}, errors.New("frame is controller-owned; use frame_id")
	}
	if !isValidOperation(req.Operation) {
		return Response{}, errors.New("operation must be status, windows, elements, screenshot, focus, or act")
	}
	if err := c.validateRequest(&req); err != nil {
		return Response{}, err
	}
	readOnly := isReadOnlyOperation(req.Operation)
	if !readOnly && c.lease == nil {
		lease, err := c.acquire()
		if err != nil {
			return Response{}, err
		}
		c.lease = lease
	}
	if !readOnly {
		c.frame = nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.call(ctx, req, c.lease)
	if err != nil {
		return resp, err
	}
	if req.Operation == "elements" && c.frame != nil && time.Since(c.frame.CapturedAt) <= 2*time.Minute {
		projectElementsToFrame(resp.Elements, *c.frame)
	}
	if resp.Frame != nil {
		f := resp.Frame
		if f.Width < 1 || f.Height < 1 || f.Width > 1280 || f.Height > 1280 || f.Display.Width <= 0 || f.Display.Height <= 0 || len(resp.Image) == 0 || len(resp.Image) > MaxImageBytes {
			return Response{}, errors.New("invalid desktop screenshot; inspect the screen before repeating any actions")
		}
		if f.Region != nil && (f.Region.Width <= 0 || f.Region.Height <= 0) {
			return Response{}, errors.New("invalid desktop screenshot region; inspect the screen before repeating any actions")
		}
		f.ID, err = runtimepath.ID()
		if err != nil {
			return Response{}, err
		}
		f.CapturedAt = time.Now().UTC()
		copyFrame := *f
		if f.Region != nil {
			r := *f.Region
			copyFrame.Region = &r
		}
		c.frame = &copyFrame
	}
	return resp, nil
}

func (c *Controller) validateRequest(req *Request) error {
	switch req.Operation {
	case "status":
		if len(req.Actions) != 0 || req.FrameID != "" || len(req.Region) != 0 || req.DisplayID != 0 || req.App != "" || req.BundleID != "" || req.PID != 0 || req.MaxResults != 0 {
			return errors.New("status does not accept extra parameters")
		}
	case "windows":
		if len(req.Actions) != 0 || req.FrameID != "" || len(req.Region) != 0 || req.DisplayID != 0 || req.App != "" || req.BundleID != "" || req.PID != 0 {
			return errors.New("windows only accepts optional max_results")
		}
		if req.MaxResults < 0 || req.MaxResults > maxWindowLimit {
			return fmt.Errorf("max_results for windows must be between 1 and %d", maxWindowLimit)
		}
	case "elements":
		if len(req.Actions) != 0 || req.FrameID != "" || len(req.Region) != 0 || req.DisplayID != 0 || req.App != "" || req.BundleID != "" {
			return errors.New("elements only accepts optional pid and max_results")
		}
		if req.PID < 0 {
			return errors.New("pid must be positive")
		}
		if req.MaxResults < 0 || req.MaxResults > maxElementLimit {
			return fmt.Errorf("max_results for elements must be between 1 and %d", maxElementLimit)
		}
	case "screenshot":
		if len(req.Actions) != 0 || req.App != "" || req.BundleID != "" || req.PID != 0 || req.MaxResults != 0 {
			return errors.New("screenshot only accepts optional display_id, or frame_id with region")
		}
		if len(req.Region) > 0 {
			if req.DisplayID != 0 {
				return errors.New("cannot combine display_id with region; region crops the referenced frame")
			}
			if c.frame == nil || req.FrameID != c.frame.ID || time.Since(c.frame.CapturedAt) > 2*time.Minute {
				return errors.New("region screenshot requires a fresh frame_id; take a screenshot first")
			}
			if err := validateRegion(req.Region, *c.frame); err != nil {
				return err
			}
			req.Frame = c.frame
		} else if req.FrameID != "" {
			return errors.New("frame_id with screenshot requires region")
		}
	case "focus":
		if len(req.Actions) != 0 || req.FrameID != "" || len(req.Region) != 0 || req.DisplayID != 0 || req.MaxResults != 0 {
			return errors.New("focus only accepts app, bundle_id, or pid")
		}
		if strings.TrimSpace(req.App) == "" && strings.TrimSpace(req.BundleID) == "" && req.PID <= 0 {
			return errors.New("focus requires at least one of app, bundle_id, or pid")
		}
		if req.PID < 0 {
			return errors.New("pid must be positive")
		}
	case "act":
		if len(req.Region) != 0 || req.DisplayID != 0 || req.App != "" || req.BundleID != "" || req.PID != 0 || req.MaxResults != 0 {
			return errors.New("act only accepts frame_id and actions")
		}
		if c.frame == nil || req.FrameID != c.frame.ID || time.Since(c.frame.CapturedAt) > 2*time.Minute {
			return errors.New("missing, stale, or consumed frame_id; take a fresh screenshot before acting")
		}
		req.Frame = c.frame
		if err := validateActions(req.Actions, *req.Frame); err != nil {
			return err
		}
	}
	return nil
}

func validateRegion(region []float64, f Frame) error {
	if len(region) != 4 {
		return errors.New("region must be [x, y, width, height] in screenshot pixels")
	}
	for _, v := range region {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("region contains invalid numbers")
		}
	}
	x, y, w, h := region[0], region[1], region[2], region[3]
	if x < 0 || y < 0 || w < minRegionPixels || h < minRegionPixels || x+w > float64(f.Width) || y+h > float64(f.Height) {
		return fmt.Errorf("region [%g,%g,%g,%g] out of frame bounds (%dx%d) or smaller than %dpx", x, y, w, h, f.Width, f.Height, minRegionPixels)
	}
	return nil
}

func projectElementsToFrame(elements []ElementInfo, f Frame) {
	for i := range elements {
		b := elements[i].Bounds
		cx := b.X + b.Width/2
		cy := b.Y + b.Height/2
		if px, py, ok := f.GlobalToPixel(cx, cy); ok {
			elements[i].Center = []float64{px, py}
			elements[i].InFrame = true
		}
	}
}

func validateActions(actions []Action, f Frame) error {
	if len(actions) < 1 || len(actions) > 8 {
		return errors.New("act requires 1–8 actions")
	}
	point := func(p []float64) bool {
		return len(p) == 2 && !math.IsNaN(p[0]) && !math.IsNaN(p[1]) && !math.IsInf(p[0], 0) && !math.IsInf(p[1], 0) && p[0] >= 0 && p[1] >= 0 && p[0] < float64(f.Width) && p[1] < float64(f.Height)
	}
	for i, a := range actions {
		var valid bool
		if (len(a.Position) > 0 && !point(a.Position)) || (len(a.To) > 0 && !point(a.To)) {
			return fmt.Errorf("invalid coordinates in Computer action %d; no actions were executed", i+1)
		}
		if len(a.Modifiers) > 0 {
			if a.Type != "click" && a.Type != "drag" && a.Type != "scroll" {
				return fmt.Errorf("modifiers are only valid for click, drag, or scroll in Computer action %d; no actions were executed", i+1)
			}
			if _, err := parseModifiers(a.Modifiers); err != nil {
				return fmt.Errorf("invalid modifiers in Computer action %d: %v; no actions were executed", i+1, err)
			}
		}
		switch a.Type {
		case "click":
			valid = point(a.Position) && (a.Button == "" || a.Button == "left" || a.Button == "right" || a.Button == "middle") && a.Clicks >= 0 && a.Clicks <= 3
		case "move":
			valid = point(a.Position)
		case "drag":
			valid = point(a.Position) && point(a.To) && (a.Button == "" || a.Button == "left" || a.Button == "right") && (a.DurationMS == 0 || (a.DurationMS >= 50 && a.DurationMS <= 2000))
		case "scroll":
			valid = (len(a.Position) == 0 || point(a.Position)) && a.DeltaX >= -2000 && a.DeltaX <= 2000 && a.DeltaY >= -2000 && a.DeltaY <= 2000 && (a.DeltaX != 0 || a.DeltaY != 0)
		case "type":
			valid = a.Text != "" && len(a.Text) <= 4096 && utf8.ValidString(a.Text)
		case "key":
			_, _, err := parseKey(a.Key)
			valid = err == nil
		case "wait":
			valid = a.Milliseconds >= 1 && a.Milliseconds <= 1000
		}
		if !valid {
			return fmt.Errorf("invalid Computer action %d (%s); no actions were executed", i+1, a.Type)
		}
	}
	return nil
}
