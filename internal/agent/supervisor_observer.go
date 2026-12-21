package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/journal"
	"ccdp/internal/sessionview"
	"ccdp/internal/supervision"
)

type managedClient struct {
	supervisor *SessionSupervisor
	run        *managedRun
	id         protocol.SessionID
	initialRun protocol.RunID
}

func (c *managedClient) current() *managedRun {
	r, err := c.supervisor.lookup(c.id)
	if err == nil {
		return r
	}
	return c.run
}

func (c *managedClient) Snapshot(ctx context.Context) (protocol.SessionView, error) {
	if err := ctx.Err(); err != nil {
		return protocol.SessionView{}, err
	}
	r := c.current()
	r.mu.Lock()
	if r.agent != nil {
		view, err := r.agent.Snapshot(ctx)
		view.RunID = r.fact.Child.Run.ID
		if r.fact.Child.Run.Status == "settling" {
			view.Phase = protocol.PhaseFinalizing
			view.Closing = false
		}
		r.mu.Unlock()
		return view, err
	}
	view := protocol.CloneSessionView(r.final)
	row := r.fact.Child
	r.mu.Unlock()
	if view.SessionID != "" {
		view.RunID = row.Run.ID
		// A closed runtime is still a readable session. Preserve its settings,
		// but expose the settled run as idle and load the bounded transcript.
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
	if row.Purpose == childPurposeReview && !row.Run.Active() && len(view.Transcript) == 0 {
		text := row.Run.Output
		if text == "" {
			text = row.Run.Error
		}
		if text != "" {
			view.Transcript = []protocol.TranscriptItem{{ID: "review-report-" + string(row.Run.ID), Kind: "assistant", Text: text, Status: "completed"}}
		}
	}
	// Recover presentation metadata without starting a runtime/provider.
	records, _, _, readErr := c.supervisor.readSessionRecords(ctx, row.SessionID)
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
					Sandbox: protocol.SandboxPolicy{NetworkAccess: s.NetworkAccess, LocalDevelopmentNetwork: s.LocalDevelopmentNetwork,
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

func (c *managedClient) Watch(ctx context.Context, cursor protocol.Cursor) (protocol.Subscription, error) {
	return supervision.Watch(ctx, c.supervisor.root.rootContext(), c)
}

func (c *managedClient) ReadOperation(ctx context.Context, id protocol.CommandID) (protocol.OperationResult, error) {
	records, blobs, _, err := c.supervisor.readSessionRecords(ctx, c.id)
	if err != nil {
		return protocol.OperationResult{ID: id}, err
	}
	return readOperationResult(ctx, records, blobs, id)
}

func (c *managedClient) ReadInput(ctx context.Context, id protocol.InputID) (protocol.InputResult, error) {
	records, _, _, err := c.supervisor.readSessionRecords(ctx, c.id)
	if err != nil {
		return protocol.InputResult{ID: id}, err
	}
	return readInputResult(ctx, records, id)
}

func (c *managedClient) AttachedRun() supervision.ObservedRun {
	r := c.current()
	r.mu.Lock()
	defer r.mu.Unlock()
	row := supervision.ObservedRun{ID: r.fact.Child.Run.ID, Status: r.fact.Child.Run.Status}
	if r.agent != nil {
		row.Runtime = r.agent
	}
	return row
}

func (c *managedClient) Submit(ctx context.Context, cmd protocol.Command) (protocol.Receipt, error) {
	cmd, err := cmd.Normalize()
	if err != nil {
		return protocol.Receipt{}, err
	}
	if cmd.SessionID != c.id {
		return protocol.Receipt{}, errors.New("command target differs from viewed session")
	}
	r := c.current()
	if cmd.Type == protocol.CommandSubmitInput {
		// A continuation command is also durable before its InputQueued fact.
		// Preserve that identity and digest check even if a later run replaced it.
		priorContinuation := c.supervisor.directory.Run(protocol.RunID("continue-" + string(cmd.ID)))
		if priorContinuation != nil {
			// Check the continuation identity before returning its input receipt.
			// A different ExpectedRunID must not reuse the command identity.
			if _, err := c.supervisor.Control(ctx, protocol.AgentControl{ID: cmd.ID, SessionID: cmd.SessionID, RunID: cmd.ExpectedRunID, Action: "continue", Text: cmd.Input.Text, Input: cmd.Input}); err != nil {
				return protocol.Receipt{}, err
			}
		}
		receipt, found, err := c.supervisor.priorChildInputReceipt(ctx, r, cmd)
		if err != nil || found {
			return receipt, err
		}
		r.mu.Lock()
		settled := !r.fact.Child.Run.Active()
		r.mu.Unlock()
		if settled || priorContinuation != nil {
			_, err := c.supervisor.Control(ctx, protocol.AgentControl{ID: cmd.ID, SessionID: cmd.SessionID, RunID: cmd.ExpectedRunID, Action: "continue", Text: cmd.Input.Text, Input: cmd.Input})
			if err != nil {
				return protocol.Receipt{}, err
			}
			return protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID, Status: protocol.ReceiptScheduled}, nil
		}
	}
	r.mu.Lock()
	locked := true
	defer func() {
		if locked {
			r.mu.Unlock()
		}
	}()
	row := r.fact.Child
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
		if !isTaskChild(row.Purpose) {
			return protocol.Receipt{}, errors.New("guardian is read-only")
		}
	case protocol.CommandApproveTool:
		if r.opts.NonInteractive {
			return protocol.Receipt{}, errors.New("approval channel unavailable")
		}
	case protocol.CommandInterrupt, protocol.CommandAnswerQuestion:
	case protocol.CommandStop:
		r.cancel()
		return protocol.Receipt{CommandID: cmd.ID, SessionID: row.SessionID, Status: protocol.ReceiptApplied}, nil
	default:
		return protocol.Receipt{}, fmt.Errorf("%s is unavailable in a child view; press Esc to return to the main agent", cmd.Type)
	}
	if r.agent == nil {
		return protocol.Receipt{}, errors.New("child has not started")
	}
	// Preserve the runtime's input identity, scheduled/applied state, revision
	// and rejection. Never manufacture a successful receipt for a queued input.
	child := r.agent
	r.beginRuntimeCommand()
	r.mu.Unlock()
	locked = false
	defer r.finishRuntimeCommand()
	return child.Submit(ctx, cmd)
}

// priorChildInputReceipt runs before continuation admission, so a duplicate
// cannot create a run which has no new input to execute.
func (s *SessionSupervisor) priorChildInputReceipt(ctx context.Context, r *managedRun, cmd protocol.Command) (protocol.Receipt, bool, error) {
	r.mu.Lock()
	stopped, done := !r.fact.Child.Run.Active(), r.done
	r.mu.Unlock()
	if stopped {
		select {
		case <-done:
		case <-ctx.Done():
			return protocol.Receipt{}, false, ctx.Err()
		}
	}
	records, _, _, err := s.readSessionRecords(ctx, cmd.SessionID)
	if errors.Is(err, os.ErrNotExist) {
		return protocol.Receipt{}, false, nil // queued child not constructed yet
	}
	if err != nil {
		return protocol.Receipt{}, false, err
	}
	body := *cmd.Input
	if body.ID == "" {
		body.ID = protocol.InputID(cmd.ID)
	}
	input := durableInputs(records)[body.ID]
	if input == nil {
		return protocol.Receipt{}, false, nil
	}
	digest, err := submitInputDigest(body)
	if err != nil {
		return protocol.Receipt{}, false, err
	}
	priorDigest, err := input.inputDigest()
	if err != nil {
		return protocol.Receipt{}, false, err
	}
	receipt := input.receipt(cmd.ID, cmd.SessionID)
	if len(records) > 0 {
		receipt.Revision.LogSeq = records[len(records)-1].Seq
	}
	if digest != priorDigest {
		receipt.Status = protocol.ReceiptRejected
		receipt.Error = &protocol.CommandError{Code: protocol.ErrorInvalidCommand, Message: "input id was already used for different text, strategy or images"}
	} else if stopped && receipt.Status == protocol.ReceiptScheduled && body.Strategy != protocol.InputMessage {
		receipt.Status = protocol.ReceiptRejected
		receipt.Error = &protocol.CommandError{Code: protocol.ErrorInvalidState, Message: "input was already accepted but not delivered before the run stopped; use a new input id to continue"}
	}
	return receipt, true, nil
}

// Work projection is updated from the same child facts as the observable stream.
// Its independent lock never calls Agent or supervisor methods; status snapshots
// can read the atomic count while holding Agent.mu without reversing lock order.
func (s *SessionSupervisor) projectOutstandingWork(row protocol.ChildSession) {
	s.directory.ProjectWork(row)
}

func (s *SessionSupervisor) publishChild(row protocol.ChildSession, event *protocol.Update, parents ...childParent) {
	s.projectOutstandingWork(row)
	for _, parent := range parents {
		if parent != nil && parent.SessionID() != s.root.SessionID() {
			parent.signalChildActivity()
		}
	}
	s.root.signalChildActivity()
	if event != nil {
		if event.Event == nil && event.Type != protocol.UpdateResyncRequired {
			return
		}
		copy := *event
		copy.Snapshot, copy.State, copy.Child = nil, nil, nil
		event = &copy
	}
	update := protocol.Update{Type: protocol.UpdateChild, Child: &protocol.ChildUpdate{Session: row, Update: event}}
	s.root.publishChildUpdate(update)
}

func (s *SessionSupervisor) publishChildOutcome(r *managedRun) {
	// A delivery receipt for the previous run can race a follow-up. Serialize
	// projection with admission so the old result never replaces the new card.
	s.publicationMu.Lock()
	r.mu.Lock()
	if s.directory.Current(r.fact.Child.SessionID) != r {
		r.mu.Unlock()
		s.publicationMu.Unlock()
		return
	}
	row := s.childRowLocked(r)
	r.mu.Unlock()
	s.publishChild(row, nil, r.parent)
	s.publicationMu.Unlock()
	r.parent.publishState()
}

func (s *SessionSupervisor) ReadTranscript(ctx context.Context, id protocol.SessionID, before uint64, limit int) (protocol.TranscriptPage, error) {
	if limit <= 0 || limit > sessionview.Window {
		limit = sessionview.Window
	}
	records, _, recoveredThrough, err := s.readSessionRecords(ctx, id)
	if err != nil {
		return protocol.TranscriptPage{}, err
	}
	// Keep only the requested page's text, not an unbounded text projection.
	// The compact identity index preserves stable pagination when later facts
	// complete tools that started before this page.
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

func (s *SessionSupervisor) readSessionRecords(ctx context.Context, id protocol.SessionID) ([]session.Record, journal.ArtifactReader, session.Cursor, error) {
	if id != protocol.SessionID(s.root.SessionID()) {
		r, err := s.lookup(id)
		if err != nil {
			return nil, nil, 0, err
		}
		r.mu.Lock()
		id = r.fact.Child.SessionID
		r.mu.Unlock()
	}
	return s.readRecordedSessionRecords(ctx, id)
}

// readRecordedSessionRecords also serves accounting traversal of descendant
// IDs found in the journal, including older nested children outside the live
// directory. Public child readers validate directory membership above.
func (s *SessionSupervisor) readRecordedSessionRecords(ctx context.Context, id protocol.SessionID) ([]session.Record, journal.ArtifactReader, session.Cursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	var reader supervision.RunRecordReader
	if id == protocol.SessionID(s.root.SessionID()) {
		reader = s.root
	} else if r := s.directory.Current(id); r != nil {
		r.mu.Lock()
		reader = r.agent
		r.mu.Unlock()
	}
	if reader != nil {
		// Keep the writer/reader handle alive for this read. Closing the owner
		// may detach it, but cannot invalidate the copied immutable records.
		records, blobs, recoveredThrough, err := reader.ReadRunRecords(ctx)
		if !errors.Is(err, session.ErrClosed) {
			return records, blobs, recoveredThrough, err
		}
	}
	// Continuations keep complete prefixes of the same session log. A newly
	// queued run may have no runtime yet, so select the newest retained prefix,
	// rather than concatenating overlapping histories or choosing an old run.
	var saved []session.Record
	var artifacts journal.ArtifactReader
	// Nested archived children need not be executable directory entries, but
	// their journals still belong to accounting traversal after a memory reopen.
	for _, child := range s.memoryChildren {
		if len(child.records) == 0 {
			continue
		}
		created, ok := child.records[0].Event.(*session.SessionCreated)
		if ok && created.SessionID == string(id) &&
			(len(saved) == 0 || child.records[len(child.records)-1].Seq > saved[len(saved)-1].Seq) {
			saved, artifacts = child.records, child.blobs
		}
	}
	for _, r := range s.directory.Runs() {
		r.mu.Lock()
		if r.fact.Child.SessionID == id && len(r.memory) > 0 &&
			(len(saved) == 0 || r.memory[len(r.memory)-1].Seq > saved[len(saved)-1].Seq) {
			saved, artifacts = r.memory, r.memoryBlobs
		}
		r.mu.Unlock()
	}
	if saved != nil {
		return append([]session.Record(nil), saved...), artifacts, saved[len(saved)-1].Seq, nil
	}
	if s.memory {
		return nil, nil, 0, os.ErrNotExist // a queued child may not have opened a writer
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
	records, blobs, _, err := s.readSessionRecords(ctx, id)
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
				messageID = inputMessageID(e.InputID)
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
	start := int(offset)
	if start < len(text) && !utf8.RuneStart(text[start]) {
		return protocol.OutputPage{}, errors.New("offset is not a UTF-8 boundary")
	}
	end := min(len(text), start+limit)
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	if end == start && start < len(text) {
		_, n := utf8.DecodeRuneInString(text[start:])
		end = start + n
	}
	return protocol.OutputPage{Text: text[start:end], Next: int64(end), Total: int64(len(text)), More: end < len(text)}, nil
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
