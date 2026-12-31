package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/projectmemory"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

func (a *Agent) extractMemoryHistory(ctx context.Context, cfg config.Config, sourceID string) (string, error) {
	return a.extractMemoryHistoryMode(ctx, cfg, sourceID, false)
}

func (a *Agent) extractMemoryHistoryMode(ctx context.Context, cfg config.Config, sourceID string, auto bool) (string, error) {
	a.mu.Lock()
	if a.memory.historyRunning {
		a.mu.Unlock()
		return "Memory history extraction is already running.", nil
	}
	a.memory.historyRunning = true
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.memory.historyRunning = false; a.mu.Unlock() }()
	if !cfg.EnableProjectMemory || cfg.MemoryReadOnly || cfg.NoSessionPersistence {
		return "", errors.New("history extraction requires writable persistent memory")
	}
	if auto && !cfg.MemoryHistory {
		return "", errors.New("automatic memory history extraction is off")
	}
	if sourceID == "" {
		sourceID = a.SessionID()
	}
	store, err := projectMemoryStore(cfg, false)
	if err != nil {
		return "", err
	}
	var job *projectmemory.HistoryJob
	if auto {
		job, err = store.BeginAutomaticHistory(ctx, sourceID)
	} else {
		job, err = store.BeginHistory(ctx, sourceID)
	}
	if errors.Is(err, projectmemory.ErrHistoryBusy) {
		return "Memory history extraction is already running.", nil
	}
	if err != nil {
		return "", err
	}
	defer job.Close()
	var records []session.Record
	if sourceID == a.SessionID() {
		records, err = a.persistenceHandle().Read(session.Beginning)
	} else {
		var snapshot *archive.Snapshot
		snapshot, err = archive.Load(cfg.SessionDir, sourceID)
		if err == nil {
			records = snapshot.Records
		}
	}
	if err != nil {
		return "", err
	}
	turns, through := projectmemory.SelectHistoryTurns(records, job.Cursor, auto, func(workspace string) bool {
		other, err := projectmemory.Open(cfg.ProjectMemoryDir, workspace, true)
		return err == nil && other.Directory() == store.Directory()
	})
	projectSnapshot, err := store.HistorySnapshot(ctx)
	if err != nil {
		return "", err
	}
	userStore, err := scopedMemoryStore(cfg, "user", false)
	if err != nil {
		return "", err
	}
	userSnapshot, err := userStore.HistorySnapshot(ctx)
	if err != nil {
		return "", err
	}
	pending := turns[:0]
	for _, turn := range turns {
		if !projectmemory.HistoryExcluded(projectSnapshot, sourceID, turn.ID) &&
			!projectmemory.HistoryExcluded(userSnapshot, sourceID, turn.ID) {
			pending = append(pending, turn)
		}
	}
	if len(pending) == 0 {
		return "No new eligible history to remember.", job.Advance(through)
	}
	input, err := projectmemory.ExtractionInput(sourceID, projectSnapshot, userSnapshot, pending)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	binding := a.modelsState.activeBinding
	metadata := requestJournalMetadata{Config: cfg.Clone(), SettingsRevision: a.sequences.settingsRev, ContextRevision: a.sequences.contextRev, CatalogVersion: a.sequences.catalogVersion, Turn: a.sequences.turnSeq, Step: a.sequences.stepSeq, HistoryLen: len(a.historyLocked())}
	a.mu.Unlock()
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	a.mu.Lock()
	a.memory.historyCancel, a.memory.historyAutomatic = cancel, auto
	if a.services.cfg.Workspace != cfg.Workspace || a.services.cfg.ProjectMemoryDir != cfg.ProjectMemoryDir {
		cancel()
	}
	a.cancelDisabledMemoryHistoryLocked()
	a.mu.Unlock()
	defer func() { cancel(); a.mu.Lock(); a.memory.historyCancel = nil; a.mu.Unlock() }()
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	req := llm.CompletionRequest{Model: binding.model, Stream: true, MaxTokens: intPtr(4096), Messages: []llm.ChatMessage{{Role: "system", Content: projectmemory.ExtractionPrompt}, {Role: "user", Content: input}}}
	prompt.ApplyGeneration(cfg, &req)
	call, err := a.prepareProviderCall(binding, req)
	if err != nil {
		return "", err
	}
	result, err := a.streamPrepared(requestCtx, "memory", call, metadata, nil, nil)
	if err != nil {
		return "", err
	}
	if (result.FinishReason != "stop" && result.FinishReason != "end_turn") || len(result.ToolCalls) != 0 {
		return "", errors.New("memory extraction did not finish")
	}
	notes, err := projectmemory.ParseExtraction(result.Text, pending)
	if err != nil {
		return "", err
	}
	// Settings changes may happen while a background request is running. The
	// settings read lock covers only local commits, never the model call.
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	current := a.configSnapshot()
	if !current.EnableProjectMemory || current.MemoryReadOnly || current.NoSessionPersistence || auto && !current.MemoryHistory || current.Workspace != cfg.Workspace || current.ProjectMemoryDir != cfg.ProjectMemoryDir {
		return "", errors.New("memory settings changed; extraction discarded")
	}
	count := 0
	// User memories also informed reconciliation. Hold their write lock while
	// checking/applying the project snapshot so a concurrent user correction wins.
	err = userStore.WithHistorySnapshot(requestCtx, userSnapshot, func() error {
		var applyErr error
		count, applyErr = store.ApplyHistory(requestCtx, projectSnapshot, sourceID, notes)
		if applyErr != nil {
			return applyErr
		}
		return job.Advance(through)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Remembered %d notes from completed history (added or updated).", count), nil
}

func (a *Agent) consolidateMemory(ctx context.Context, cfg config.Config, dryRun bool) (string, error) {
	return a.consolidateMemoryMode(ctx, cfg, dryRun, false)
}

func (a *Agent) consolidateMemoryMode(ctx context.Context, cfg config.Config, dryRun, auto bool) (string, error) {
	a.mu.Lock()
	if a.memory.historyRunning {
		a.mu.Unlock()
		return "Memory maintenance is already running.", nil
	}
	a.memory.historyRunning = true
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.memory.historyRunning = false; a.mu.Unlock() }()
	if !cfg.EnableProjectMemory || (!dryRun && (cfg.MemoryReadOnly || cfg.NoSessionPersistence)) {
		return "", errors.New("memory consolidation requires writable persistent memory")
	}
	if auto && !cfg.MemoryHistory {
		return "", errors.New("automatic memory consolidation is off")
	}
	store, err := projectMemoryStore(cfg, dryRun)
	if err != nil {
		return "", err
	}
	var job *projectmemory.ConsolidationJob
	if !dryRun {
		job, err = store.BeginConsolidation(ctx)
		if errors.Is(err, projectmemory.ErrHistoryBusy) {
			return "Memory maintenance is already running.", nil
		}
		if err != nil {
			return "", err
		}
		defer job.Close()
	}
	projectSnapshot, err := store.HistorySnapshot(ctx)
	if err != nil {
		return "", err
	}
	activeProject := 0
	for _, e := range projectSnapshot {
		if !e.Deleted {
			activeProject++
		}
	}
	if activeProject == 0 {
		if job != nil {
			_ = job.MarkConsolidated(time.Now().UTC())
		}
		return "No project memories to consolidate.", nil
	}
	userStore, err := scopedMemoryStore(cfg, "user", dryRun)
	if err != nil {
		return "", err
	}
	userSnapshot, err := userStore.HistorySnapshot(ctx)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	input, err := projectmemory.ConsolidationInput(now, projectSnapshot, userSnapshot, store.Usage())
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	binding := a.modelsState.activeBinding
	metadata := requestJournalMetadata{Config: cfg.Clone(), SettingsRevision: a.sequences.settingsRev, ContextRevision: a.sequences.contextRev, CatalogVersion: a.sequences.catalogVersion, Turn: a.sequences.turnSeq, Step: a.sequences.stepSeq, HistoryLen: len(a.historyLocked())}
	a.mu.Unlock()
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	a.mu.Lock()
	a.memory.historyCancel, a.memory.historyAutomatic = cancel, auto
	if a.services.cfg.Workspace != cfg.Workspace || a.services.cfg.ProjectMemoryDir != cfg.ProjectMemoryDir {
		cancel()
	}
	a.cancelDisabledMemoryHistoryLocked()
	a.mu.Unlock()
	defer func() { cancel(); a.mu.Lock(); a.memory.historyCancel = nil; a.mu.Unlock() }()
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	req := llm.CompletionRequest{Model: binding.model, Stream: true, MaxTokens: intPtr(4096), Messages: []llm.ChatMessage{{Role: "system", Content: projectmemory.ConsolidationPrompt}, {Role: "user", Content: input}}}
	prompt.ApplyGeneration(cfg, &req)
	call, err := a.prepareProviderCall(binding, req)
	if err != nil {
		return "", err
	}
	result, err := a.streamPrepared(requestCtx, "memory", call, metadata, nil, nil)
	if err != nil {
		return "", err
	}
	if (result.FinishReason != "stop" && result.FinishReason != "end_turn") || len(result.ToolCalls) != 0 {
		return "", errors.New("memory consolidation did not finish")
	}
	plan, err := projectmemory.ParseConsolidation(result.Text)
	if err != nil {
		return "", err
	}
	if dryRun {
		return formatConsolidationPreview(plan), nil
	}
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	current := a.configSnapshot()
	if !current.EnableProjectMemory || current.MemoryReadOnly || current.NoSessionPersistence || auto && !current.MemoryHistory || current.Workspace != cfg.Workspace || current.ProjectMemoryDir != cfg.ProjectMemoryDir {
		return "", errors.New("memory settings changed; consolidation discarded")
	}
	if plan.IsEmpty() {
		if err := job.MarkConsolidated(now); err != nil {
			return "", err
		}
		return "Project memories are already tidy; no changes needed.", nil
	}
	var stats projectmemory.ConsolidationStats
	err = userStore.WithHistorySnapshot(requestCtx, userSnapshot, func() error {
		var applyErr error
		stats, applyErr = store.ApplyConsolidation(requestCtx, projectSnapshot, plan)
		if applyErr != nil {
			return applyErr
		}
		return job.MarkConsolidated(now)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Consolidated project memories: merged %d, updated %d, retired %d.", stats.Merged, stats.Updated, stats.Retired), nil
}

func formatConsolidationPreview(plan projectmemory.ConsolidationPlan) string {
	if plan.IsEmpty() {
		return "Dry run: project memories are already tidy; no changes proposed."
	}
	var out strings.Builder
	out.WriteString("Dry run (no files modified):\n")
	for _, m := range plan.Merges {
		fmt.Fprintf(&out, "- merge %s -> %s [%s]: %s\n", strings.Join(m.SourceIDs, ", "), m.TargetID, m.Kind, m.Title)
	}
	for _, u := range plan.Updates {
		fmt.Fprintf(&out, "- update %s [%s]: %s\n", u.ID, u.Kind, u.Title)
	}
	for _, r := range plan.Retires {
		fmt.Fprintf(&out, "- retire %s: %s\n", r.ID, r.Reason)
	}
	return strings.TrimSpace(out.String())
}

// A single idle worker submits ordinary, tracked operations. It never spawns a
// child agent and cannot outlive provider/session teardown. Default-off history
// extraction does not make extra model calls during normal conversations.
func (a *Agent) startMemoryHistoryWorker() {
	if a.children.childState != nil || a.services.cfg.NoSessionPersistence {
		return
	}
	a.memory.historyDone = make(chan struct{})
	go func() {
		defer close(a.memory.historyDone)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-a.lifecycle.rootCtx.Done():
				return
			case <-ticker.C:
			}
			a.mu.Lock()
			cfg := cloneConfig(a.services.cfg)
			ready := cfg.EnableProjectMemory && cfg.MemoryHistory && !cfg.MemoryReadOnly && !a.turn.busy && !a.lifecycle.settling && !a.lifecycle.closing && time.Since(a.turn.workStartedAt) >= time.Minute && time.Since(a.memory.historyAttempt) >= 5*time.Minute
			a.mu.Unlock()
			if !ready {
				continue
			}
			a.mu.Lock()
			a.memory.historyAttempt = time.Now()
			a.mu.Unlock()
			_, _ = a.Submit(a.lifecycle.rootCtx, protocol.Command{Type: protocol.CommandProjectMemory, ProjectMemory: &protocol.ProjectMemoryCommand{Action: "extract-auto"}})
			if store, err := projectMemoryStore(cfg, false); err == nil {
				if due, err := store.ConsolidationDue(cfg.SessionDir, a.SessionID(), time.Now().UTC()); err == nil && due {
					_, _ = a.Submit(a.lifecycle.rootCtx, protocol.Command{Type: protocol.CommandProjectMemory, ProjectMemory: &protocol.ProjectMemoryCommand{Action: "consolidate-auto"}})
				}
			}
		}
	}()
}

// Called with a.mu held whenever settings are installed.
func (a *Agent) cancelDisabledMemoryHistoryLocked() {
	if a.memory.historyCancel == nil {
		return
	}
	cfg := a.services.cfg
	if !cfg.EnableProjectMemory || cfg.MemoryReadOnly || cfg.NoSessionPersistence || a.memory.historyAutomatic && !cfg.MemoryHistory {
		a.memory.historyCancel()
	}
}
