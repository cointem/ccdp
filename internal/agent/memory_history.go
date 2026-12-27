package agent

import (
	"context"
	"errors"
	"fmt"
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
	if a.memoryHistoryRunning {
		a.mu.Unlock()
		return "Memory history extraction is already running.", nil
	}
	a.memoryHistoryRunning = true
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.memoryHistoryRunning = false; a.mu.Unlock() }()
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
	a.memoryHistoryCancel, a.memoryHistoryAutomatic = cancel, auto
	if a.services.cfg.Workspace != cfg.Workspace || a.services.cfg.ProjectMemoryDir != cfg.ProjectMemoryDir {
		cancel()
	}
	a.cancelDisabledMemoryHistoryLocked()
	a.mu.Unlock()
	defer func() { cancel(); a.mu.Lock(); a.memoryHistoryCancel = nil; a.mu.Unlock() }()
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

// A single idle worker submits ordinary, tracked operations. It never spawns a
// child agent and cannot outlive provider/session teardown. Default-off history
// extraction does not make extra model calls during normal conversations.
func (a *Agent) startMemoryHistoryWorker() {
	if a.children.childState != nil || a.services.cfg.NoSessionPersistence {
		return
	}
	a.memoryHistoryDone = make(chan struct{})
	go func() {
		defer close(a.memoryHistoryDone)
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
			ready := cfg.EnableProjectMemory && cfg.MemoryHistory && !cfg.MemoryReadOnly && !a.turn.busy && !a.lifecycle.settling && !a.lifecycle.closing && time.Since(a.turn.workStartedAt) >= time.Minute && time.Since(a.memoryHistoryAttempt) >= 5*time.Minute
			a.mu.Unlock()
			if !ready {
				continue
			}
			a.mu.Lock()
			a.memoryHistoryAttempt = time.Now()
			a.mu.Unlock()
			_, _ = a.Submit(a.lifecycle.rootCtx, protocol.Command{Type: protocol.CommandProjectMemory, ProjectMemory: &protocol.ProjectMemoryCommand{Action: "extract-auto"}})
		}
	}()
}

// Called with a.mu held whenever settings are installed.
func (a *Agent) cancelDisabledMemoryHistoryLocked() {
	if a.memoryHistoryCancel == nil {
		return
	}
	cfg := a.services.cfg
	if !cfg.EnableProjectMemory || cfg.MemoryReadOnly || cfg.NoSessionPersistence || a.memoryHistoryAutomatic && !cfg.MemoryHistory {
		a.memoryHistoryCancel()
	}
}
