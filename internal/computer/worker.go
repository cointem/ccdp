package computer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"ccdp/internal/execution"
	"ccdp/internal/runtimepath"
)

const workerArgument = "--ccdp-internal-computer"

func init() {
	if len(os.Args) != 2 || os.Args[1] != workerArgument {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var req Request
	dec := json.NewDecoder(io.LimitReader(os.Stdin, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		os.Exit(2)
	}
	resp := runWorker(ctx, req, nativeCall)
	if err := json.NewEncoder(os.Stdout).Encode(resp); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

// RequestAccess is called only in response to the launcher's explicit flag.
// Model invocations preflight access without triggering OS prompts.
func RequestAccess(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := callWorker(ctx, Request{Operation: "authorize"}, nil)
	if err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	if r.Status == nil {
		return errors.New("Computer permission probe returned no status")
	}
	return r.Status.Check()
}

func callWorker(ctx context.Context, req Request, lease *os.File) (Response, error) {
	var resp Response
	exe, err := os.Executable()
	if err != nil {
		return resp, err
	}
	wire, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	cmd := exec.CommandContext(ctx, exe, workerArgument)
	// No provider credentials, shell startup files, project environment or cwd.
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=en_US.UTF-8"}
	cmd.Stdin = bytes.NewReader(wire)
	// Retain the desktop lock if the parent crashes while input is in flight.
	// The helper owns the inherited descriptor until its bounded request exits.
	if lease != nil {
		cmd.ExtraFiles = []*os.File{lease}
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// A native input primitive always releases its keys/buttons before the
	// worker observes cancellation. Allow it to finish before forced cleanup.
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return resp, err
	}
	if err := cmd.Start(); err != nil {
		return resp, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, 4<<20))
	_ = stdout.Close()
	waitErr := cmd.Wait()
	decodeErr := json.Unmarshal(data, &resp)
	// A complete response is authoritative even if cancellation raced exit.
	if readErr == nil && decodeErr == nil {
		return resp, nil
	}
	err = errors.Join(readErr, waitErr, decodeErr)
	if req.Operation == "act" || req.Operation == "focus" {
		return resp, &execution.OutcomeUnknownError{Cause: err}
	}
	return resp, fmt.Errorf("Computer worker failed: %w", err)
}

func displayForRect(status Status, r Rect) uint32 {
	if r.Width <= 0 || r.Height <= 0 {
		return status.Display.ID
	}
	cx := r.X + r.Width/2
	cy := r.Y + r.Height/2
	for _, d := range status.Displays {
		if cx >= d.X && cx < d.X+d.Width && cy >= d.Y && cy < d.Y+d.Height {
			return d.ID
		}
	}
	return status.Display.ID
}

func runWorker(ctx context.Context, req Request, native func(map[string]any) Response) Response {
	if req.Operation == "status" || req.Operation == "authorize" {
		return native(map[string]any{"operation": req.Operation})
	}
	if !isValidOperation(req.Operation) {
		return Response{Error: "unsupported Computer operation"}
	}
	statusResp := native(map[string]any{"operation": "status"})
	if statusResp.Error != "" {
		return statusResp
	}
	if statusResp.Status == nil {
		return Response{Error: "missing desktop status"}
	}
	if err := statusResp.Status.Check(); err != nil {
		statusResp.Error = err.Error()
		return statusResp
	}
	st := *statusResp.Status

	switch req.Operation {
	case "windows":
		limit := req.MaxResults
		if limit <= 0 {
			limit = defaultWindowLimit
		}
		return native(map[string]any{"operation": "windows", "max_results": limit})

	case "elements":
		limit := req.MaxResults
		if limit <= 0 {
			limit = defaultElementLimit
		}
		return native(map[string]any{"operation": "elements", "pid": req.PID, "max_results": limit})

	case "focus":
		focusResp := native(map[string]any{
			"operation": "focus",
			"app":       req.App,
			"bundle_id": req.BundleID,
			"pid":       req.PID,
		})
		if focusResp.Error != "" {
			return focusResp
		}
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
			return Response{Focused: focusResp.Focused, Error: "cancelled after focus; take a fresh screenshot"}
		}
		targetDisplayID := st.Display.ID
		if focusResp.Focused != nil {
			targetDisplayID = displayForRect(st, focusResp.Focused.Bounds)
		}
		shot := native(map[string]any{"operation": "screenshot", "display_id": targetDisplayID})
		shot.Focused = focusResp.Focused
		if shot.Error != "" {
			shot.Error = "Application focused; screenshot failed: " + shot.Error
		}
		return shot

	case "screenshot":
		if len(req.Region) > 0 {
			if req.Frame == nil {
				return Response{Error: "region screenshot requires a fresh frame"}
			}
			curDisplay, ok := st.FindDisplay(req.Frame.Display.ID)
			if !ok || !curDisplay.SameBounds(req.Frame.Display) {
				return Response{Error: "display changed; take a fresh full screenshot before cropping"}
			}
			if err := validateRegion(req.Region, *req.Frame); err != nil {
				return Response{Error: err.Error()}
			}
			topLeft := req.Frame.PixelToGlobal([]float64{req.Region[0], req.Region[1]})
			bottomRight := req.Frame.PixelToGlobal([]float64{req.Region[0] + req.Region[2], req.Region[1] + req.Region[3]})
			globalRegion := Rect{
				X:      topLeft[0],
				Y:      topLeft[1],
				Width:  bottomRight[0] - topLeft[0],
				Height: bottomRight[1] - topLeft[1],
			}
			sourceRect := map[string]any{
				"x":      globalRegion.X - curDisplay.X,
				"y":      globalRegion.Y - curDisplay.Y,
				"width":  globalRegion.Width,
				"height": globalRegion.Height,
			}
			shot := native(map[string]any{
				"operation":   "screenshot",
				"display_id":  curDisplay.ID,
				"source_rect": sourceRect,
			})
			if shot.Frame != nil && shot.Frame.Region == nil {
				r := globalRegion
				shot.Frame.Region = &r
			}
			return shot
		}
		targetDisplay, ok := st.FindDisplay(req.DisplayID)
		if !ok {
			return Response{Error: fmt.Sprintf("display %d not found; check status for active displays", req.DisplayID)}
		}
		return native(map[string]any{"operation": "screenshot", "display_id": targetDisplay.ID})

	case "act":
		if req.Frame == nil {
			return Response{Error: "display changed; take a fresh screenshot before acting"}
		}
		curDisplay, ok := st.FindDisplay(req.Frame.Display.ID)
		if !ok || !curDisplay.SameBounds(req.Frame.Display) {
			return Response{Error: "display changed; take a fresh screenshot before acting"}
		}
		if err := validateActions(req.Actions, *req.Frame); err != nil {
			return Response{Error: err.Error()}
		}
		completed := 0
		for _, action := range req.Actions {
			if err := ctx.Err(); err != nil {
				return Response{Completed: completed, Error: "cancelled; inspect a fresh screenshot before continuing; do not repeat completed actions"}
			}
			if action.Type == "wait" {
				select {
				case <-time.After(time.Duration(action.Milliseconds) * time.Millisecond):
				case <-ctx.Done():
					return Response{Completed: completed, Error: "cancelled during wait; do not repeat completed actions"}
				}
			} else {
				// Convert screenshot pixels to global display points (including
				// Retina scaling, cropped regions, and nonzero display origins).
				action.Position = req.Frame.PixelToGlobal(action.Position)
				action.To = req.Frame.PixelToGlobal(action.To)
				var key uint16
				var keyFlags uint64
				if action.Type == "key" {
					key, keyFlags, _ = parseKey(action.Key)
				}
				modFlags, _ := parseModifiers(action.Modifiers)
				r := native(map[string]any{
					"operation":      "action",
					"action":         action,
					"key_code":       key,
					"key_flags":      keyFlags,
					"modifier_flags": modFlags,
				})
				if r.Error != "" {
					r.Completed = completed
					return r
				}
			}
			completed++
		}
		// Give the application one short paint interval, not a model polling loop.
		select {
		case <-time.After(150 * time.Millisecond):
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			return Response{Completed: completed, Error: "cancelled after actions; take a fresh screenshot, do not repeat completed actions"}
		}
		shot := native(map[string]any{"operation": "screenshot", "display_id": curDisplay.ID})
		shot.Completed = completed
		if completed > 0 && shot.Error != "" {
			shot.Error = "Actions completed; screenshot failed: " + shot.Error + ". Take a fresh screenshot; do not repeat actions."
		}
		return shot
	}
	return Response{Error: "unsupported Computer operation"}
}

// The lease spans observations and actions so two sessions cannot race the
// same desktop. OS locks are released even when the owning ccdp process dies.
func lockDesktop() (*os.File, error) {
	dir, err := runtimepath.EnsurePrivate(runtimepath.DefaultRoot())
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Open(filepath.Join(dir, "computer.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "computer.lock")
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		file.Close()
		return nil, errors.New("Computer lock must be a private regular file")
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.New("another ccdp session owns the desktop; close that session before using Computer")
	}
	return file, nil
}
