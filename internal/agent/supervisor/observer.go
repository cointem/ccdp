package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/journal"
	"ccdp/internal/sessionview"
	"ccdp/internal/supervision"
	"ccdp/internal/tooling"
)

type ManagedClient struct {
	supervisor *SessionSupervisor
	run        *ManagedRun
	id         protocol.SessionID
	initialRun protocol.RunID
}

func (s *SessionSupervisor) NewClient(run *ManagedRun, id protocol.SessionID) *ManagedClient {
	return &ManagedClient{supervisor: s, run: run, id: id}
}

func (c *ManagedClient) current() *ManagedRun {
	r, err := c.supervisor.Lookup(c.id)
	if err == nil {
		return r
	}
	return c.run
}

func (c *ManagedClient) Snapshot(ctx context.Context) (protocol.SessionView, error) {
	if err := ctx.Err(); err != nil {
		return protocol.SessionView{}, err
	}
	r := c.current()
	r.Mu.Lock()
	if r.Agent != nil {
		view, err := r.Agent.Snapshot(ctx)
		view.RunID = r.Fact.Child.Run.ID
		if r.Fact.Child.Run.Status == "settling" {
			view.Phase = protocol.PhaseFinalizing
			view.Closing = false
		}
		r.Mu.Unlock()
		return view, err
	}
	view := protocol.CloneSessionView(r.Final)
	row := r.Fact.Child
	r.Mu.Unlock()
	if view.SessionID != "" {
		view.RunID = row.Run.ID
		view.Busy, view.Closing, view.Phase = false, false, protocol.PhaseIdle
		view.Approval, view.Question = nil, nil
		if view.Transcript == nil {
			page, err := c.supervisor.ReadTranscript(ctx, row.SessionID, 0, sessionview.Window)
			if err != nil {
				return view, err
			}
			view.Transcript, view.TranscriptMore, view.TranscriptPrompt = page.Items, page.More, page.Prompt
		}
		data, _ := json.Marshal(view)
		var clone protocol.SessionView
		_ = json.Unmarshal(data, &clone)
		return clone, nil
	}
	view = protocol.SessionView{SessionID: row.SessionID, RunID: row.Run.ID, Busy: row.Run.Active(), Phase: protocol.PhaseIdle, Usage: row.Run.Usage}
	view.Settings.Workspace = row.Workspace
	if row.Run.Active() {
		view.Phase = protocol.PhasePreparing
	}
	if row.Approval != nil {
		view.Approval, view.Phase = row.Approval, protocol.PhaseWaitingApproval
	}
	page, err := c.supervisor.ReadTranscript(ctx, row.SessionID, 0, sessionview.Window)
	if err != nil && !errors.Is(err, os.ErrNotExist) && row.Run.Status != "queued" && row.Run.Status != "starting" {
		return view, err
	}
	view.Transcript, view.TranscriptMore, view.TranscriptPrompt = page.Items, page.More, page.Prompt
	if row.Purpose == PurposeReview && !row.Run.Active() && len(view.Transcript) == 0 {
		text := row.Run.Output
		if text == "" {
			text = row.Run.Error
		}
		if text != "" {
			view.Transcript = []protocol.TranscriptItem{{ID: "review-report-" + string(row.Run.ID), Kind: "assistant", Text: text, Status: "completed"}}
		}
	}
	records, _, _, readErr := c.supervisor.ReadSessionRecords(ctx, row.SessionID)
	if readErr == nil {
		for _, record := range records {
			if usage, ok := record.Event.(*session.UsageChanged); ok {
				view.Usage.Cache = usage.Usage.Cache
			}
			if changed, ok := record.Event.(*session.SettingsChanged); ok {
				s := changed.Settings
				window := s.EffectiveContextWindow
				if window == 0 {
					window = s.ContextWindow
				}
				maxOutputTokens := 0
				if s.MaxOutputTokens != nil {
					maxOutputTokens = *s.MaxOutputTokens
				}
				view.Settings = protocol.SettingsSnapshot{
					Workspace: s.Workspace,
					Revision:  changed.Revision,
					Model:     protocol.ModelBinding{Model: s.Model, Provider: s.Provider, Endpoint: s.Endpoint},

					Permission: protocol.PermissionPolicy{Mode: s.PermissionPolicy, AlwaysAllow: s.AlwaysAllow, AlwaysDeny: s.AlwaysDeny, Revision: changed.Revision},
					Sandbox: protocol.SandboxPolicy{
						AdditionalDirectories:         s.AdditionalDirectories,
						AdditionalReadOnlyDirectories: s.AdditionalReadOnlyDirectories,
						DisallowedDirectories:         s.DisallowedDirectories, Revision: changed.Revision},
					ReasoningEffort: s.ReasoningEffort, Verbosity: s.Verbosity,
					ContextWindow: window, CompactThreshold: s.CompactThreshold,
					MaxOutputTokens: maxOutputTokens, MaxTurns: s.MaxTurns,
				}
			}
			view.Revision.LogSeq = uint64(record.Seq)
		}
	}
	return view, nil
}

func (c *ManagedClient) Watch(ctx context.Context, cursor protocol.Cursor) (protocol.Subscription, error) {
	return supervision.Watch(ctx, c.supervisor.root.RootContext(), c)
}

func (c *ManagedClient) ReadOperation(ctx context.Context, id protocol.CommandID) (protocol.OperationResult, error) {
	records, blobs, _, err := c.supervisor.ReadSessionRecords(ctx, c.id)
	if err != nil {
		return protocol.OperationResult{ID: id}, err
	}
	return c.supervisor.hooks.ReadOperationResult(ctx, records, blobs, id)
}

func (c *ManagedClient) ReadInput(ctx context.Context, id protocol.InputID) (protocol.InputResult, error) {
	records, _, _, err := c.supervisor.ReadSessionRecords(ctx, c.id)
	if err != nil {
		return protocol.InputResult{ID: id}, err
	}
	return c.supervisor.hooks.ReadInputResult(ctx, records, id)
}

func (c *ManagedClient) AttachedRun() supervision.ObservedRun {
	r := c.current()
	r.Mu.Lock()
	defer r.Mu.Unlock()
	row := supervision.ObservedRun{ID: r.Fact.Child.Run.ID, Status: r.Fact.Child.Run.Status}
	if r.Agent != nil {
		row.Runtime = r.Agent
	}
	return row
}

func (c *ManagedClient) Submit(ctx context.Context, cmd protocol.Command) (protocol.Receipt, error) {
	cmd, err := cmd.Normalize()
	if err != nil {
		return protocol.Receipt{}, err
	}
	if cmd.SessionID != c.id {
		return protocol.Receipt{}, errors.New("command target differs from viewed session")
	}
	r := c.current()
	if cmd.Type == protocol.CommandSubmitInput {
		priorContinuation := c.supervisor.directory.Run(protocol.RunID("continue-" + string(cmd.ID)))
		if priorContinuation != nil {
			if _, err := c.supervisor.Control(ctx, protocol.AgentControl{ID: cmd.ID, SessionID: cmd.SessionID, RunID: cmd.ExpectedRunID, Action: "continue", Text: cmd.Input.Text, Input: cmd.Input}); err != nil {
				return protocol.Receipt{}, err
			}
		}
		receipt, found, err := c.supervisor.PriorChildInputReceipt(ctx, r, cmd)
		if err != nil || found {
			return receipt, err
		}
		r.Mu.Lock()
		settled := !r.Fact.Child.Run.Active()
		r.Mu.Unlock()
		if settled || priorContinuation != nil {
			_, err := c.supervisor.Control(ctx, protocol.AgentControl{ID: cmd.ID, SessionID: cmd.SessionID, RunID: cmd.ExpectedRunID, Action: "continue", Text: cmd.Input.Text, Input: cmd.Input})
			if err != nil {
				return protocol.Receipt{}, err
			}
			return protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID, Status: protocol.ReceiptScheduled}, nil
		}
	}
	r.Mu.Lock()
	locked := true
	defer func() {
		if locked {
			r.Mu.Unlock()
		}
	}()
	row := r.Fact.Child
	if cmd.SessionID != row.SessionID {
		return protocol.Receipt{}, errors.New("command target differs from viewed session")
	}
	expected := cmd.ExpectedRunID
	if expected == "" {
		expected = c.initialRun
	}
	if expected != row.Run.ID {
		return protocol.Receipt{}, protocol.ErrStaleRun
	}
	if !row.Run.Active() || row.Run.Status == "settling" {
		return protocol.Receipt{}, errors.New("run settled; use continue")
	}
	switch cmd.Type {
	case protocol.CommandSubmitInput:
		if !IsTaskChild(row.Purpose) {
			return protocol.Receipt{}, errors.New("guardian is read-only")
		}
	case protocol.CommandApproveTool:
		if r.Prepared.NonInteractive {
			return protocol.Receipt{}, errors.New("approval channel unavailable")
		}
	case protocol.CommandInterrupt, protocol.CommandAnswerQuestion:
	case protocol.CommandStop:
		r.Cancel()
		return protocol.Receipt{CommandID: cmd.ID, SessionID: row.SessionID, Status: protocol.ReceiptApplied}, nil
	default:
		return protocol.Receipt{}, fmt.Errorf("%s is unavailable in a child view; press Esc to return to the main agent", cmd.Type)
	}
	if r.Agent == nil {
		return protocol.Receipt{}, errors.New("child has not started")
	}
	child := r.Agent
	r.BeginRuntimeCommand()
	r.Mu.Unlock()
	locked = false
	defer r.FinishRuntimeCommand()
	return child.Submit(ctx, cmd)
}

func (s *SessionSupervisor) PriorChildInputReceipt(ctx context.Context, r *ManagedRun, cmd protocol.Command) (protocol.Receipt, bool, error) {
	r.Mu.Lock()
	stopped, done := !r.Fact.Child.Run.Active(), r.Done
	r.Mu.Unlock()
	if stopped {
		select {
		case <-done:
		case <-ctx.Done():
			return protocol.Receipt{}, false, ctx.Err()
		}
	}
	records, _, _, err := s.ReadSessionRecords(ctx, cmd.SessionID)
	if errors.Is(err, os.ErrNotExist) {
		return protocol.Receipt{}, false, nil
	}
	if err != nil {
		return protocol.Receipt{}, false, err
	}
	return s.hooks.PriorInputReceipt(records, cmd, stopped)
}

func (s *SessionSupervisor) projectOutstandingWork(row protocol.ChildSession) {
	s.directory.ProjectWork(row)
}

func (s *SessionSupervisor) PublishChild(row protocol.ChildSession, event *protocol.Update, parents ...Parent) {
	s.projectOutstandingWork(row)
	for _, parent := range parents {
		if parent != nil && parent.SessionID() != s.root.SessionID() {
			parent.SignalChildActivity()
		}
	}
	s.root.SignalChildActivity()
	if event != nil {
		if event.Event == nil && event.Type != protocol.UpdateResyncRequired {
			return
		}
		copy := *event
		copy.Snapshot, copy.State, copy.Child = nil, nil, nil
		event = &copy
	}
	update := protocol.Update{Type: protocol.UpdateChild, Child: &protocol.ChildUpdate{Session: row, Update: event}}
	s.root.PublishChildUpdate(update)
}

func (s *SessionSupervisor) PublishChildOutcome(r *ManagedRun) {
	s.publicationMu.Lock()
	r.Mu.Lock()
	if s.directory.Current(r.Fact.Child.SessionID) != r {
		r.Mu.Unlock()
		s.publicationMu.Unlock()
		return
	}
	row := s.childRowLocked(r)
	r.Mu.Unlock()
	s.PublishChild(row, nil, r.Parent)
	s.publicationMu.Unlock()
	r.Parent.PublishState()
}

func (s *SessionSupervisor) ReadTranscript(ctx context.Context, id protocol.SessionID, before uint64, limit int) (protocol.TranscriptPage, error) {
	if limit <= 0 || limit > sessionview.Window {
		limit = sessionview.Window
	}
	records, _, recoveredThrough, err := s.ReadSessionRecords(ctx, id)
	if err != nil {
		return protocol.TranscriptPage{}, err
	}
	t := sessionview.NewTranscript(before, limit)
	if err := t.ReplayRecords(ctx, records, recoveredThrough); err != nil {
		return protocol.TranscriptPage{}, err
	}
	items, _, prompt := t.SnapshotWithPrompt()
	var cursor uint64
	if len(items) > 0 {
		cursor = t.Position(items[0].ID)
	}
	return protocol.TranscriptPage{Items: items, Prompt: prompt, Before: cursor, More: cursor > 1}, nil
}

func (s *SessionSupervisor) ReadSessionRecords(ctx context.Context, id protocol.SessionID) ([]session.Record, journal.ArtifactReader, session.Cursor, error) {
	if id != protocol.SessionID(s.root.SessionID()) {
		r, err := s.Lookup(id)
		if err != nil {
			return nil, nil, 0, err
		}
		r.Mu.Lock()
		id = r.Fact.Child.SessionID
		r.Mu.Unlock()
	}
	return s.ReadRecordedSessionRecords(ctx, id)
}

func (s *SessionSupervisor) ReadRecordedSessionRecords(ctx context.Context, id protocol.SessionID) ([]session.Record, journal.ArtifactReader, session.Cursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	var reader supervision.RunRecordReader
	if id == protocol.SessionID(s.root.SessionID()) {
		reader = s.root
	} else if r := s.directory.Current(id); r != nil {
		r.Mu.Lock()
		reader = r.Agent
		r.Mu.Unlock()
	}
	if reader != nil {
		records, blobs, recoveredThrough, err := reader.ReadRunRecords(ctx)
		if !errors.Is(err, session.ErrClosed) {
			return records, blobs, recoveredThrough, err
		}
	}
	var saved []session.Record
	var artifacts journal.ArtifactReader
	for _, child := range s.memoryChildren {
		if len(child.Records) == 0 {
			continue
		}
		created, ok := child.Records[0].Event.(*session.SessionCreated)
		if ok && created.SessionID == string(id) &&
			(len(saved) == 0 || child.Records[len(child.Records)-1].Seq > saved[len(saved)-1].Seq) {
			saved, artifacts = child.Records, child.Blobs
		}
	}
	for _, r := range s.directory.Runs() {
		r.Mu.Lock()
		if r.Fact.Child.SessionID == id && len(r.Memory) > 0 &&
			(len(saved) == 0 || r.Memory[len(r.Memory)-1].Seq > saved[len(saved)-1].Seq) {
			saved, artifacts = r.Memory, r.MemoryBlobs
		}
		r.Mu.Unlock()
	}
	if saved != nil {
		return append([]session.Record(nil), saved...), artifacts, saved[len(saved)-1].Seq, nil
	}
	if s.memory {
		return nil, nil, 0, os.ErrNotExist
	}
	store, err := session.OpenJSONLReadOnly(s.sessionDir, string(id))
	if err != nil {
		return nil, nil, 0, err
	}
	defer store.Close()
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	records, err := store.Read(session.Beginning)
	if ctx.Err() != nil {
		return nil, nil, 0, ctx.Err()
	}
	var recoveredThrough session.Cursor
	if len(records) > 0 {
		recoveredThrough = records[len(records)-1].Seq
	}
	return records, session.OpenArtifactStoreReadOnly(filepath.Join(s.sessionDir, string(id))), recoveredThrough, err
}

func (s *SessionSupervisor) ReadOutput(ctx context.Context, id protocol.SessionID, itemID string, offset int64, limit int) (protocol.OutputPage, error) {
	if itemID == "" {
		return protocol.OutputPage{}, errors.New("item_id required; read session history first to select an item")
	}
	if offset < 0 {
		return protocol.OutputPage{}, errors.New("negative output offset")
	}
	if limit <= 0 || limit > 64<<10 {
		limit = 64 << 10
	}
	records, blobs, _, err := s.ReadSessionRecords(ctx, id)
	if err != nil {
		return protocol.OutputPage{}, err
	}
	var text string
	var ref *session.BlobRef
	found := false
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return protocol.OutputPage{}, err
		}
		switch e := record.Event.(type) {
		case *session.InputQueued:
			messageID := e.MessageID
			if messageID == "" {
				messageID = protocol.InputMessageID(protocol.InputID(e.InputID))
			}
			if messageID == itemID {
				text = e.Text
				found = true
			}
		case *session.AssistantCommitted:
			if value, blob, ok := committedOutput(e, itemID); ok {
				text, ref, found = value, blob, true
			}
		case *session.ConversationReset:
			for _, message := range e.Messages {
				committed := &session.AssistantCommitted{TurnID: e.TurnID, StepID: e.StepID, Message: message}
				if value, blob, ok := committedOutput(committed, itemID); ok {
					text, ref, found = value, blob, true
				}
			}
		case *session.ToolFinished:
			if sessionview.ToolID(e.TurnID, e.StepID, e.CallID) == itemID {
				text = e.Result.Text
				ref = e.RawOutput
				if ref == nil {
					ref = e.Result.Blob
				}
				found = true
			}
		case *session.TurnFinished:
			if "error:"+e.TurnID == itemID {
				text = e.Error
				found = true
			}
		}
	}
	if !found {
		return protocol.OutputPage{}, fmt.Errorf("saved transcript item %q not found", itemID)
	}
	if ref != nil {
		if blobs == nil {
			return protocol.OutputPage{}, errors.New("output artifact unavailable")
		}
		data, err := blobs.Read(*ref, 64<<20)
		if err != nil {
			return protocol.OutputPage{}, err
		}
		text = string(data)
	}
	if offset > int64(len(text)) {
		return protocol.OutputPage{}, errors.New("offset exceeds output length")
	}
	return tooling.OutputPage(text, offset, limit)
}

func committedOutput(e *session.AssistantCommitted, itemID string) (text string, ref *session.BlobRef, found bool) {
	if strings.HasPrefix(itemID, e.Message.MessageID+":segment:") {
		var answer strings.Builder
		for _, block := range e.Message.Content {
			if block.Kind == session.ContentText {
				answer.WriteString(block.Text)
			}
		}
		for _, item := range sessionview.CommittedSegments(*e, answer.String()) {
			if item.ID == itemID {
				text, found = item.Text, true
				break
			}
		}
	}
	if "reasoning:"+e.Message.MessageID == itemID && e.Message.ReasoningContent != "" {
		text = e.Message.ReasoningContent
		found = true
	}
	for _, block := range e.Message.Content {
		if result := block.ToolResult; result != nil && sessionview.ToolID(e.TurnID, e.StepID, result.CallID) == itemID && !found {
			text = result.Text
			ref = result.Blob
			found = true
		}
	}
	if e.Message.MessageID == itemID {
		found = true
		text = ""
		for _, block := range e.Message.Content {
			if block.Kind == session.ContentText {
				text += block.Text
			}
		}
	}
	return
}
