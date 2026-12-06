package computer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"ccdp/internal/execution"
)

func testFrame() Frame {
	return Frame{ID: "observation", Width: 1000, Height: 500, Display: Display{ID: 1, X: -200, Y: 100, Width: 2000, Height: 1000}, CapturedAt: time.Now()}
}

func TestControllerRequiresFreshObservationAndDoesNotReplay(t *testing.T) {
	for _, outcome := range []string{"success", "partial", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			calls, locks := 0, 0
			var lease *os.File
			c := &Controller{acquire: func() (*os.File, error) {
				locks++
				var err error
				lease, err = os.CreateTemp(t.TempDir(), "lease")
				return lease, err
			}, call: func(_ context.Context, req Request, _ *os.File) (Response, error) {
				calls++
				if req.Operation == "act" {
					if req.Frame == nil {
						t.Fatal("missing trusted frame")
					}
					if outcome == "unknown" {
						return Response{}, &execution.OutcomeUnknownError{Cause: errors.New("worker died")}
					}
					if outcome == "partial" {
						return Response{Completed: 1, Error: "interrupted"}, nil
					}
				}
				f := testFrame()
				return Response{Frame: &f, Image: []byte("jpeg")}, nil
			}}
			ctx := context.Background()
			req := Request{Operation: "act", FrameID: "invented", Actions: []Action{{Type: "key", Key: "cmd+l"}}}
			if _, err := c.Run(ctx, req); err == nil || calls != 0 || locks != 0 {
				t.Fatal("acted without screenshot")
			}
			r, err := c.Run(ctx, Request{Operation: "screenshot"})
			if err != nil {
				t.Fatal(err)
			}
			req.FrameID = r.Frame.ID
			_, err = c.Run(ctx, req)
			if (err != nil) != (outcome == "unknown") {
				t.Fatal(err)
			}
			if calls != 2 || locks != 1 {
				t.Fatalf("unexpected replay/lease count: %d/%d", calls, locks)
			}
			if _, err := c.Run(ctx, req); err == nil || calls != 2 {
				t.Fatal("reused consumed frame")
			}
			c.Close()
			c.Close()
			if _, err := lease.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatal("lease not released")
			}
			if _, err := c.Run(ctx, Request{Operation: "screenshot"}); err == nil || calls != 2 {
				t.Fatal("closed controller ran")
			}
		})
	}
}

func TestActionBatchValidatedBeforeAnySideEffects(t *testing.T) {
	frame := testFrame()
	for _, invalid := range []Action{
		{Type: "click", Position: []float64{1000, 0}}, {Type: "move", Position: []float64{-1, 0}},
		{Type: "drag", Position: []float64{1, 1}}, {Type: "scroll", DeltaY: 2001},
		{Type: "type", Text: strings.Repeat("x", 4097)}, {Type: "key", Key: "cmd+unknown"},
		{Type: "wait", Milliseconds: 1001}, {Type: "shell", Text: "whoami"},
	} {
		calls := 0
		c := &Controller{frame: &frame, call: func(context.Context, Request, *os.File) (Response, error) { calls++; return Response{}, nil }}
		_, err := c.Run(context.Background(), Request{Operation: "act", FrameID: frame.ID, Actions: []Action{{Type: "key", Key: "enter"}, invalid}})
		if err == nil || calls != 0 {
			t.Fatalf("invalid batch executed: %+v", invalid)
		}
	}
	frame.CapturedAt = time.Now().Add(-3 * time.Minute)
	c := &Controller{frame: &frame}
	if _, err := c.Run(context.Background(), Request{Operation: "act", FrameID: frame.ID, Actions: []Action{{Type: "key", Key: "enter"}}}); err == nil {
		t.Fatal("expired frame accepted")
	}
}

func TestWorkerCoordinatesPermissionsAndCancellation(t *testing.T) {
	for _, scenario := range []string{"ok", "permission", "display", "cancel", "capture"} {
		t.Run(scenario, func(t *testing.T) {
			f := testFrame()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var actions []Action
			captures := 0
			native := func(req map[string]any) Response {
				switch req["operation"] {
				case "status":
					s := Status{Supported: true, ScreenRecording: true, Accessibility: scenario != "permission", Display: f.Display}
					if scenario == "display" {
						s.Display.Width++
					}
					return Response{Status: &s}
				case "action":
					actions = append(actions, req["action"].(Action))
					if scenario == "cancel" {
						cancel()
					}
					return Response{}
				case "screenshot":
					captures++
					if scenario == "capture" {
						return Response{Error: "capture failed"}
					}
					return Response{Frame: &f, Image: []byte("jpeg")}
				}
				t.Fatalf("unexpected native operation: %v", req)
				return Response{}
			}
			r := runWorker(ctx, Request{Operation: "act", Frame: &f, Actions: []Action{{Type: "click", Position: []float64{500, 250}}, {Type: "type", Text: "中文🙂"}}}, native)
			if scenario == "permission" || scenario == "display" {
				if len(actions) != 0 || captures != 0 || r.Error == "" {
					t.Fatalf("ran with no authority: %+v", r)
				}
				return
			}
			if !reflect.DeepEqual(actions[0].Position, []float64{800, 600}) {
				t.Fatalf("wrong coordinate transform: %+v", actions[0])
			}
			if scenario == "cancel" {
				if len(actions) != 1 || r.Completed != 1 || captures != 0 || r.Error == "" {
					t.Fatalf("cancelled batch continued: %+v", r)
				}
				return
			}
			if len(actions) != 2 || r.Completed != 2 || captures != 1 {
				t.Fatalf("wrong batch outcome: %+v", r)
			}
			if scenario == "capture" && !strings.Contains(r.Error, "do not repeat") {
				t.Fatal("lost partial completion warning")
			}
		})
	}
}

func TestDesktopLeaseExclusiveAndReleased(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	release, err := lockDesktop()
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	if other, err := lockDesktop(); err == nil {
		other.Close()
		t.Fatal("two sessions own desktop")
	}
	release.Close()
	other, err := lockDesktop()
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
}

func TestWorkerStatusDoesNotPromptOrCapture(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := callWorker(ctx, Request{Operation: "status"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status == nil || r.Frame != nil || len(r.Image) != 0 || r.Completed != 0 {
		t.Fatalf("invalid read-only probe: %+v", r)
	}
}

func TestDesktopLeaseSurvivesParentDescriptorClose(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	lease, err := lockDesktop()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/cat")
	cmd.ExtraFiles = []*os.File{lease}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lease.Close()
	if other, err := lockDesktop(); err == nil {
		other.Close()
		t.Error("worker lost the desktop lease when parent closed its descriptor")
	}
	input.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	other, err := lockDesktop()
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
}

func TestKeyAliasesAndModifiers(t *testing.T) {
	cases := []struct {
		key      string
		wantCode uint16
		wantFlag uint64
	}{
		{"return", 36, 0},
		{"esc", 53, 0},
		{"cmd+shift+s", 1, (1 << 20) | (1 << 17)},
		{"command+option+arrow_left", 123, (1 << 20) | (1 << 19)},
		{"control+pgdn", 121, 1 << 18},
		{"meta + del", 117, 1 << 20},
	}
	for _, tc := range cases {
		code, flags, err := parseKey(tc.key)
		if err != nil {
			t.Fatalf("parseKey(%q) unexpected error: %v", tc.key, err)
		}
		if code != tc.wantCode || flags != tc.wantFlag {
			t.Fatalf("parseKey(%q) = (%d, %d), want (%d, %d)", tc.key, code, flags, tc.wantCode, tc.wantFlag)
		}
	}
	if _, _, err := parseKey(""); err == nil {
		t.Fatal("empty key accepted")
	}
	flags, err := parseModifiers([]string{"cmd", "opt", "shift"})
	if err != nil || flags != (1<<20)|(1<<19)|(1<<17) {
		t.Fatalf("parseModifiers failed: flags=%d err=%v", flags, err)
	}
	if _, err := parseModifiers([]string{"cmd", "bogus"}); err == nil {
		t.Fatal("invalid modifier accepted")
	}
}

func TestExtendedActionValidation(t *testing.T) {
	frame := testFrame()
	validBatch := []Action{
		{Type: "click", Position: []float64{100, 100}, Button: "middle", Clicks: 1},
		{Type: "click", Position: []float64{100, 100}, Button: "left", Clicks: 3, Modifiers: []string{"cmd", "shift"}},
		{Type: "drag", Position: []float64{10, 10}, To: []float64{200, 200}, Button: "right", Modifiers: []string{"alt"}, DurationMS: 300},
		{Type: "scroll", Position: []float64{50, 50}, DeltaY: -120, Modifiers: []string{"cmd"}},
	}
	if err := validateActions(validBatch, frame); err != nil {
		t.Fatalf("valid extended actions rejected: %v", err)
	}
	invalidCases := []Action{
		{Type: "click", Position: []float64{10, 10}, Clicks: 4},
		{Type: "click", Position: []float64{10, 10}, Modifiers: []string{"invalid"}},
		{Type: "drag", Position: []float64{10, 10}, To: []float64{20, 20}, Button: "middle"},
		{Type: "drag", Position: []float64{10, 10}, To: []float64{20, 20}, DurationMS: 10},
		{Type: "drag", Position: []float64{10, 10}, To: []float64{20, 20}, DurationMS: 2500},
		{Type: "scroll", Position: []float64{1000, 0}, DeltaY: 10},
		{Type: "type", Text: "hi", Modifiers: []string{"cmd"}},
	}
	for _, bad := range invalidCases {
		if err := validateActions([]Action{bad}, frame); err == nil {
			t.Fatalf("invalid action accepted: %+v", bad)
		}
	}
}

func TestRegionZoomAndCoordinateProjection(t *testing.T) {
	display := Display{ID: 1, X: -200, Y: 100, Width: 2000, Height: 1000, Main: true}
	var gotSourceRect map[string]any
	var gotAction Action
	var gotShotDisplay uint32

	native := func(req map[string]any) Response {
		switch req["operation"] {
		case "status":
			return Response{Status: &Status{Supported: true, ScreenRecording: true, Accessibility: true, Display: display, Displays: []Display{display}}}
		case "screenshot":
			gotShotDisplay, _ = req["display_id"].(uint32)
			if sr, ok := req["source_rect"].(map[string]any); ok {
				gotSourceRect = sr
				return Response{Frame: &Frame{Width: 400, Height: 200, Display: display}, Image: []byte("zoom")}
			}
			return Response{Frame: &Frame{Width: 1000, Height: 500, Display: display}, Image: []byte("full")}
		case "action":
			gotAction = req["action"].(Action)
			return Response{}
		}
		t.Fatalf("unexpected native op: %v", req)
		return Response{}
	}

	c := &Controller{
		acquire: func() (*os.File, error) { return os.CreateTemp(t.TempDir(), "lease") },
		call: func(ctx context.Context, req Request, _ *os.File) (Response, error) {
			return runWorker(ctx, req, native), nil
		},
	}
	defer c.Close()

	// 1. Full screenshot
	fullResp, err := c.Run(context.Background(), Request{Operation: "screenshot"})
	if err != nil || fullResp.Frame == nil {
		t.Fatalf("full screenshot failed: %v", err)
	}

	// 2. Zoom into pixel region [250, 100, 200, 100] of 1000x500 frame
	// Logical display is 2000x1000 at (-200, 100), so source_rect should be (500, 200, 400, 200)
	// and global region should be (300, 300, 400, 200).
	zoomResp, err := c.Run(context.Background(), Request{
		Operation: "screenshot",
		FrameID:   fullResp.Frame.ID,
		Region:    []float64{250, 100, 200, 100},
	})
	if err != nil || zoomResp.Frame == nil || zoomResp.Frame.Region == nil {
		t.Fatalf("zoom screenshot failed: resp=%+v err=%v", zoomResp, err)
	}
	if gotSourceRect["x"] != 500.0 || gotSourceRect["y"] != 200.0 || gotSourceRect["width"] != 400.0 || gotSourceRect["height"] != 200.0 {
		t.Fatalf("unexpected source_rect: %+v", gotSourceRect)
	}
	wantRegion := Rect{X: 300, Y: 300, Width: 400, Height: 200}
	if *zoomResp.Frame.Region != wantRegion {
		t.Fatalf("unexpected frame region: %+v, want %+v", *zoomResp.Frame.Region, wantRegion)
	}

	// 3. Click center [200, 100] of the 400x200 zoomed frame -> global (500, 400)
	actResp, err := c.Run(context.Background(), Request{
		Operation: "act",
		FrameID:   zoomResp.Frame.ID,
		Actions:   []Action{{Type: "click", Position: []float64{200, 100}}},
	})
	if err != nil || actResp.Error != "" {
		t.Fatalf("act on zoomed frame failed: resp=%+v err=%v", actResp, err)
	}
	if !reflect.DeepEqual(gotAction.Position, []float64{500, 400}) {
		t.Fatalf("wrong global coordinate from zoomed frame: %+v", gotAction.Position)
	}
	if gotShotDisplay != display.ID || actResp.Frame.Region != nil {
		t.Fatalf("post-act screenshot should be full display: display=%d region=%+v", gotShotDisplay, actResp.Frame.Region)
	}
}

func TestMultiDisplayWindowsElementsAndFocus(t *testing.T) {
	mainDisp := Display{ID: 1, X: 0, Y: 0, Width: 1440, Height: 900, Main: true}
	extDisp := Display{ID: 2, X: 1440, Y: 0, Width: 2560, Height: 1440, Main: false}
	var lastShotDisplay uint32

	native := func(req map[string]any) Response {
		switch req["operation"] {
		case "status":
			return Response{Status: &Status{
				Supported: true, ScreenRecording: true, Accessibility: true,
				Display: mainDisp, Displays: []Display{mainDisp, extDisp},
			}}
		case "windows":
			return Response{Windows: []WindowInfo{{ID: 10, PID: 42, App: "Safari", Title: "Docs", Bounds: Rect{X: 1500, Y: 100, Width: 800, Height: 600}}}}
		case "elements":
			return Response{Elements: []ElementInfo{
				{Role: "AXButton", Title: "Save", Bounds: Rect{X: 1440 + 640 - 40, Y: 360 - 15, Width: 80, Height: 30}, Enabled: true},
				{Role: "AXButton", Title: "Offscreen", Bounds: Rect{X: 100, Y: 100, Width: 80, Height: 30}, Enabled: true},
			}}
		case "focus":
			return Response{Focused: &WindowInfo{ID: 10, PID: 42, App: "Safari", Bounds: Rect{X: 1500, Y: 100, Width: 800, Height: 600}, Active: true}}
		case "screenshot":
			lastShotDisplay, _ = req["display_id"].(uint32)
			d := mainDisp
			if lastShotDisplay == extDisp.ID {
				d = extDisp
			}
			return Response{Frame: &Frame{Width: 1280, Height: 720, Display: d}, Image: []byte("jpeg")}
		}
		t.Fatalf("unexpected native op: %v", req)
		return Response{}
	}

	c := &Controller{
		acquire: func() (*os.File, error) { return os.CreateTemp(t.TempDir(), "lease") },
		call: func(ctx context.Context, req Request, _ *os.File) (Response, error) {
			return runWorker(ctx, req, native), nil
		},
	}
	defer c.Close()

	// windows is read-only and does not require a lease
	winResp, err := c.Run(context.Background(), Request{Operation: "windows"})
	if err != nil || len(winResp.Windows) != 1 || c.lease != nil {
		t.Fatalf("windows failed or acquired lease: resp=%+v err=%v lease=%v", winResp, err, c.lease)
	}

	// focus activates app on external display and screenshots that display
	focusResp, err := c.Run(context.Background(), Request{Operation: "focus", App: "Safari"})
	if err != nil || focusResp.Error != "" || focusResp.Frame == nil || lastShotDisplay != extDisp.ID {
		t.Fatalf("focus failed: resp=%+v err=%v display=%d", focusResp, err, lastShotDisplay)
	}

	// elements does not consume the active frame and projects in-frame element centers to pixels
	elResp, err := c.Run(context.Background(), Request{Operation: "elements"})
	if err != nil || len(elResp.Elements) != 2 {
		t.Fatalf("elements failed: resp=%+v err=%v", elResp, err)
	}
	if !elResp.Elements[0].InFrame || !reflect.DeepEqual(elResp.Elements[0].Center, []float64{320, 180}) {
		t.Fatalf("unexpected projected element: %+v", elResp.Elements[0])
	}
	if elResp.Elements[1].InFrame || len(elResp.Elements[1].Center) != 0 {
		t.Fatalf("off-display element should not be marked in_frame: %+v", elResp.Elements[1])
	}

	// invalid display_id fails cleanly
	badDispResp, err := c.Run(context.Background(), Request{Operation: "screenshot", DisplayID: 9999})
	if err != nil || badDispResp.Error == "" {
		t.Fatalf("unknown display_id should fail: resp=%+v err=%v", badDispResp, err)
	}
}
