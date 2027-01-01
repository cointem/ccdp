package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

func (s *Service) RunRestore(ctx context.Context, cmd protocol.Command) (string, error) {
	w := cmd.Workflow
	if w.Action != "list" {
		release, err := s.host.ReserveWorkspaceMutation()
		if err != nil {
			return "", err
		}
		defer release()
	}
	store := s.Store()
	points, err := s.RecoveryPoints()
	if err != nil {
		return "", err
	}
	if w.Action == "list" {
		b, _ := json.MarshalIndent(points, "", "  ")
		return string(b), nil
	}
	if w.Action == "create" {
		p, err := s.CaptureRecoveryPoint(ctx, string(cmd.ID), w.Message)
		if err != nil {
			return "", err
		}
		p.After = p.Before
		if _, err = s.host.CommitAuxiliary(p.ID+"-sealed", p); err != nil {
			return "", err
		}
		return "checkpoint " + p.ID + " created; /rewind prepare " + p.ID + " --mode both previews recovery", nil
	}
	if w.Action == "prepare" {
		var point session.RecoveryPointRecorded
		for _, p := range points {
			if p.ID == w.ID {
				point = p
				break
			}
		}
		if point.ID == "" {
			return "", errors.New("recovery point not found")
		}
		resolved, _ := filepath.EvalSymlinks(s.host.Workspace())
		if point.Workspace != resolved {
			return "", errors.New("recovery point belongs to another workspace")
		}
		current, err := s.CaptureRestoreFiles(ctx, point, w.Mode)
		if err != nil {
			return "", err
		}
		var plan changes.Plan
		if w.Mode == "conversation" {
			plan, err = store.Prepare(current, current, current, nil)
		} else if w.Scope == "snapshot" {
			if point.Before == "" {
				return "", errors.New("this recovery point contains file-tool edits only; no full workspace snapshot was captured")
			}
			target, loadErr := store.LoadSnapshot(point.Before)
			if loadErr != nil {
				return "", loadErr
			}
			plan, err = store.Prepare(current, target, current, w.Paths)
		} else {
			plan, err = s.InverseMutationPlan(point, current, w.Paths)
		}
		if err != nil {
			return "", err
		}
		if len(w.Resolutions) > 0 {
			plan, err = store.Resolve(plan, w.Resolutions)
			if err != nil {
				return "", err
			}
		}
		binding := restoreBinding{point, w.Mode, plan}
		id, err := store.PutValue(binding)
		if err != nil {
			return "", err
		}
		b, _ := json.MarshalIndent(map[string]any{"plan_id": id, "mode": w.Mode, "edits": plan.Edits, "apply": "/rewind apply " + id}, "", "  ")
		return string(b), nil
	}
	if w.Action != "apply" && w.Action != "recover" {
		return "", errors.New("unknown restore action")
	}
	var binding restoreBinding
	if err := store.Value(w.ID, &binding); err != nil {
		return "", err
	}
	rows, err := s.host.ReadRecords()
	if err != nil {
		return "", err
	}
	var restoration session.RestoreRecorded
	for _, row := range rows {
		switch v := row.Event.(type) {
		case *session.RestoreRecorded:
			if v.ID == w.ID {
				restoration = *v
			}
		case session.RestoreRecorded:
			if v.ID == w.ID {
				restoration = v
			}
		}
	}
	if restoration.Status == "completed" {
		return "already restored " + binding.Mode + " to " + binding.Point.ID, nil
	}
	if restoration.Status == "" && w.Action == "recover" {
		return "", errors.New("restore has not started; apply the prepared plan first")
	}
	if restoration.Status == "" && time.Since(binding.Plan.CreatedAt) > 30*time.Minute {
		return "", errors.New("restore plan expired; prepare again")
	}
	if s.host.HasActiveProcesses() {
		return "", errors.New("stop managed background processes before restoring")
	}
	if restoration.Status == "" {
		before, err := s.CaptureRestoreFiles(ctx, binding.Point, binding.Mode)
		if err != nil {
			return "", err
		}
		if binding.Mode == "conversation" || binding.Point.Before == "" {
			before.ID = ""
		}
		backup, err := s.CaptureRecoveryContext(before, "restore-"+w.ID, "Before restoring "+binding.Point.ID)
		if err != nil {
			return "", err
		}
		var h string
		var desired []messages.Message
		if binding.Mode == "conversation" || binding.Mode == "both" {
			if err = store.Value(binding.Point.History, &desired); err != nil {
				return "", err
			}
			h, err = store.PutValue(desired)
			if err != nil {
				return "", err
			}
		}
		restoration = session.RestoreRecorded{ID: w.ID, Status: "started", History: h, Backup: backup.ID}
		if _, err = s.host.CommitAuxiliary("restore-start-"+w.ID, restoration); err != nil {
			return "", err
		}
	}

	if binding.Mode == "conversation" || binding.Mode == "both" {
		var target []messages.Message
		if err := store.Value(restoration.History, &target); err != nil {
			return "", err
		}
		if err := s.host.ValidateHistoryReplacement(target, "restore-"+w.ID); err != nil {
			return "", fmt.Errorf("restore conversation: %w", err)
		}
		activeChildren, err := s.host.HasActiveChildren(ctx)
		if err != nil {
			return "", err
		}
		if activeChildren {
			return "", errors.New("stop active children before restoring conversation")
		}
		if err := s.host.CancelRunInputs("restore-" + w.ID); err != nil {
			return "", err
		}
	}
	if binding.Mode != "conversation" {
		for _, edit := range binding.Plan.Edits {
			if edit.Conflict != "" {
				return "", changes.ErrConflict
			}
			if err := s.host.AuthorizeWrite(ctx, cmd.ID, filepath.Join(binding.Plan.Root, edit.Path), w.ID); err != nil {
				return "", err
			}
		}
		j, err := store.ApplyWithRecorder(ctx, binding.Plan, s.host.SandboxSnapshot(), s.RecordWrite)
		if err != nil {
			b, _ := json.Marshal(j)
			return string(b), err
		}
	}
	var history []messages.Message
	if binding.Mode == "code" {
		history = s.host.HistoryClone()
		id := "restore-notice-" + w.ID
		found := false
		for _, message := range history {
			if message.ID == id {
				found = true
				break
			}
		}
		if !found {
			history = append(history, messages.Message{
				ID:        id,
				Role:      messages.RoleSystem,
				Content:   "Workspace restored using checkpoint " + binding.Point.ID + ". Re-read affected files before further changes.",
				CreatedAt: binding.Plan.CreatedAt,
			})
		}
	} else if err = store.Value(restoration.History, &history); err != nil {
		return "", err
	}
	err = s.host.ReplaceHistory(history, "restore-"+w.ID)
	if err != nil {
		return "files restored; conversation recording requires recover", err
	}
	restoration.Status = "completed"
	if _, err = s.host.CommitAuxiliary("restore-complete-"+w.ID, restoration); err != nil {
		return "files restored; completion requires recover", err
	}

	s.host.ClearTrackedFiles()
	s.host.PublishRestored(binding.Mode, binding.Point.ID)
	return "restored " + binding.Mode + " to " + binding.Point.ID, nil
}
