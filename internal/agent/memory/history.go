package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/projectmemory"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

func (s *Service) ExtractHistory(ctx context.Context, cfg config.Config, sourceID string) (string, error) {
	return s.ExtractHistoryMode(ctx, cfg, sourceID, false)
}

func (s *Service) ExtractHistoryMode(ctx context.Context, cfg config.Config, sourceID string, auto bool) (string, error) {
	s.mu.Lock()
	if s.historyRunning {
		s.mu.Unlock()
		return "Memory history extraction is already running.", nil
	}
	s.historyRunning = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.historyRunning = false; s.mu.Unlock() }()
	if !cfg.EnableProjectMemory || cfg.MemoryReadOnly || cfg.NoSessionPersistence {
		return "", errors.New("history extraction requires writable persistent memory")
	}
	if auto && !cfg.MemoryHistory {
		return "", errors.New("automatic memory history extraction is off")
	}
	if sourceID == "" {
		sourceID = s.host.SessionID()
	}
	store, err := Store(cfg, false)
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
	if sourceID == s.host.SessionID() {
		records, err = s.host.ReadOwnRecords()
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
	userStore, err := ScopedStore(cfg, "user", false)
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
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	currentCfg := s.host.ConfigSnapshot()
	s.mu.Lock()
	s.historyCancel, s.historyAutomatic = cancel, auto
	if currentCfg.Workspace != cfg.Workspace || currentCfg.ProjectMemoryDir != cfg.ProjectMemoryDir {
		cancel()
	}
	s.cancelIfDisabledLocked(currentCfg)
	s.mu.Unlock()
	defer func() { cancel(); s.mu.Lock(); s.historyCancel = nil; s.mu.Unlock() }()
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	result, err := s.host.StreamMaintenance(requestCtx, cfg, projectmemory.ExtractionPrompt, input, &llm.ResponseFormat{
		Name:   "memory_extraction",
		Schema: projectmemory.ExtractionSchema(),
		Strict: true,
	})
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
	count := 0
	// Settings changes may happen while a background request is running. The
	// settings read lock covers only local commits, never the model call.
	err = s.host.WithSettingsReadLock(func(current config.Config) error {
		if !current.EnableProjectMemory || current.MemoryReadOnly || current.NoSessionPersistence || auto && !current.MemoryHistory || current.Workspace != cfg.Workspace || current.ProjectMemoryDir != cfg.ProjectMemoryDir {
			return errors.New("memory settings changed; extraction discarded")
		}
		// User memories also informed reconciliation. Hold their write lock while
		// checking/applying the project snapshot so a concurrent user correction wins.
		return userStore.WithHistorySnapshot(requestCtx, userSnapshot, func() error {
			var applyErr error
			count, applyErr = store.ApplyHistory(requestCtx, projectSnapshot, sourceID, notes)
			if applyErr != nil {
				return applyErr
			}
			return job.Advance(through)
		})
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Remembered %d notes from completed history (added or updated).", count), nil
}

func (s *Service) Consolidate(ctx context.Context, cfg config.Config, dryRun bool) (string, error) {
	return s.ConsolidateMode(ctx, cfg, dryRun, false)
}

func (s *Service) ConsolidateMode(ctx context.Context, cfg config.Config, dryRun, auto bool) (string, error) {
	s.mu.Lock()
	if s.historyRunning {
		s.mu.Unlock()
		return "Memory maintenance is already running.", nil
	}
	s.historyRunning = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.historyRunning = false; s.mu.Unlock() }()
	if !cfg.EnableProjectMemory || (!dryRun && (cfg.MemoryReadOnly || cfg.NoSessionPersistence)) {
		return "", errors.New("memory consolidation requires writable persistent memory")
	}
	if auto && !cfg.MemoryHistory {
		return "", errors.New("automatic memory consolidation is off")
	}
	store, err := Store(cfg, dryRun)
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
	userStore, err := ScopedStore(cfg, "user", dryRun)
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
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	currentCfg := s.host.ConfigSnapshot()
	s.mu.Lock()
	s.historyCancel, s.historyAutomatic = cancel, auto
	if currentCfg.Workspace != cfg.Workspace || currentCfg.ProjectMemoryDir != cfg.ProjectMemoryDir {
		cancel()
	}
	s.cancelIfDisabledLocked(currentCfg)
	s.mu.Unlock()
	defer func() { cancel(); s.mu.Lock(); s.historyCancel = nil; s.mu.Unlock() }()
	if err := requestCtx.Err(); err != nil {
		return "", err
	}
	result, err := s.host.StreamMaintenance(requestCtx, cfg, projectmemory.ConsolidationPrompt, input, &llm.ResponseFormat{
		Name:   "memory_consolidation",
		Schema: projectmemory.ConsolidationSchema(),
		Strict: true,
	})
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
	var stats projectmemory.ConsolidationStats
	emptyPlan := false
	err = s.host.WithSettingsReadLock(func(current config.Config) error {
		if !current.EnableProjectMemory || current.MemoryReadOnly || current.NoSessionPersistence || auto && !current.MemoryHistory || current.Workspace != cfg.Workspace || current.ProjectMemoryDir != cfg.ProjectMemoryDir {
			return errors.New("memory settings changed; consolidation discarded")
		}
		if plan.IsEmpty() {
			emptyPlan = true
			return job.MarkConsolidated(now)
		}
		return userStore.WithHistorySnapshot(requestCtx, userSnapshot, func() error {
			var applyErr error
			stats, applyErr = store.ApplyConsolidation(requestCtx, projectSnapshot, plan)
			if applyErr != nil {
				return applyErr
			}
			return job.MarkConsolidated(now)
		})
	})
	if err != nil {
		return "", err
	}
	if emptyPlan {
		return "Project memories are already tidy; no changes needed.", nil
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

// StartWorker runs a single idle worker that submits ordinary tracked
// operations for automatic history extraction and consolidation.
func (s *Service) StartWorker() {
	cfg := s.host.ConfigSnapshot()
	if s.host.IsChild() || cfg.NoSessionPersistence {
		return
	}
	done := make(chan struct{})
	s.mu.Lock()
	s.historyDone = done
	s.mu.Unlock()
	rootCtx := s.host.RootContext()
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-rootCtx.Done():
				return
			case <-ticker.C:
			}
			s.mu.Lock()
			last := s.historyAttempt
			s.mu.Unlock()
			cfg, ready := s.host.CanRunAutoMaintenance(last)
			if !ready {
				continue
			}
			s.mu.Lock()
			s.historyAttempt = time.Now()
			s.mu.Unlock()
			s.host.SubmitAutoCommand(rootCtx, "extract-auto")
			if store, err := Store(cfg, false); err == nil {
				if due, err := store.ConsolidationDue(cfg.SessionDir, s.host.SessionID(), time.Now().UTC()); err == nil && due {
					s.host.SubmitAutoCommand(rootCtx, "consolidate-auto")
				}
			}
		}
	}()
}

// WaitWorker waits for the background maintenance worker to exit during Close.
func (s *Service) WaitWorker() {
	s.mu.Lock()
	done := s.historyDone
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// CancelIfDisabled cancels an in-flight maintenance request if settings turned
// memory or automatic history off. Safe to call while the host holds its lock.
func (s *Service) CancelIfDisabled(cfg config.Config) {
	s.mu.Lock()
	s.cancelIfDisabledLocked(cfg)
	s.mu.Unlock()
}

func (s *Service) cancelIfDisabledLocked(cfg config.Config) {
	if s.historyCancel == nil {
		return
	}
	if !cfg.EnableProjectMemory || cfg.MemoryReadOnly || cfg.NoSessionPersistence || s.historyAutomatic && !cfg.MemoryHistory {
		s.historyCancel()
	}
}
