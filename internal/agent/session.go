package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
)

// OpenSession prepares an independent Agent handle for a saved session. It
// never mutates this Agent: the caller can atomically replace its UI handle
// only after OpenSession succeeds, then close the old handle.
func (a *Agent) OpenSession(id string) (*Agent, error) {
	if a == nil || a.services.cfg == nil {
		return nil, errors.New("agent: cannot open a session from a nil agent")
	}
	a.mu.Lock()
	busy, closing := a.turn.busy, a.lifecycle.closing
	// Clone all mutable config state while holding the Agent lock. The opened
	// handle must not share provider maps, policy slices, or session channels
	// with the source; a late command on the old handle must never be consumed
	// by the new session.
	cfg := cloneConfig(&a.services.baseCfg)
	a.mu.Unlock()
	if busy {
		return nil, errors.New("agent: cannot open a session while a turn is running")
	}
	if closing {
		return nil, errors.New("agent: cannot open a session while closing")
	}
	var snapshot *archive.Snapshot
	var opts Options
	var err error
	if cfg.NoSessionPersistence {
		catalog := a.memorySessionCatalog()
		if err = a.retainMemorySession(catalog); err != nil {
			return nil, err
		}
		catalog.mu.Lock()
		if saved := catalog.sessions[id]; saved != nil {
			snapshot = saved.snapshot
			opts.memoryCoding, opts.memoryChildren = saved.coding, saved.children
		}
		catalog.mu.Unlock()
	}
	if snapshot == nil {
		snapshot, err = archive.Load(cfg.SessionDir, id)
	}
	if err != nil {
		return nil, err
	}
	opened, err := resumeWithOptions(&cfg, snapshot, opts)
	if err == nil && cfg.NoSessionPersistence {
		opened.services.memorySessions = a.memorySessionCatalog()
	}
	return opened, err
}

// Agent lineage accessors (guarded by mu). Set by Fork; persisted in the session log.
// parentID is the session this one branched from, branchPoint the history
// index the branch starts at, branchSummary an LLM summary of the abandoned
// direction so the new branch knows what was already tried.
func (a *Agent) Lineage() (parentID string, branchPoint int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.conversation.durable.ParentID, a.conversation.durable.BranchPoint
}

// branchSummarySystem is the summarization prompt for an abandoned branch:
// unlike compaction, the goal is "what was tried so it is not repeated".
const branchSummarySystem = `You summarize an abandoned direction of work so a fresh
agent branch knows what was already tried without repeating it. In dense
factual prose: the goal, what was done and attempted, and the outcome or
blockers. Do NOT call any tool. Output the summary only.`

// summarizeBranchFrozen condenses the abandoned suffix with one immutable
// provider binding and the source root context captured by Fork. Keeping the
// provider and model together prevents a concurrent model switch from mixing
// request metadata with the wrong provider. It uses the same prepared-call and
// journal boundary as main turns and compaction.
func (a *Agent) summarizeBranchFrozen(span []messages.Message, binding modelBinding, rootCtx context.Context, metadata requestJournalMetadata) (string, error) {
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	if binding.client == nil {
		return "", errors.New("agent: fork summary provider is unavailable")
	}
	ctx, cancel := context.WithTimeout(rootCtx, 2*time.Minute)
	defer cancel()
	req := llm.CompletionRequest{
		ReasoningEffort: metadata.Config.ReasoningEffort,
		Verbosity:       metadata.Config.Verbosity,
		Model:           binding.model,
		Messages: []llm.ChatMessage{
			{Role: "system", Content: branchSummarySystem},
			{Role: "user", Content: "Summarize this abandoned direction of work.\n\n--- conversation ---\n" + renderSpanView(span, 4000)},
		},
		Stream:    true,
		MaxTokens: intPtr(1024),
	}
	prompt.ApplyGeneration(metadata.Config, &req)
	call, err := a.prepareProviderCall(binding, req)
	if err != nil {
		return "", err
	}
	res, err := a.streamPrepared(ctx, "fork", call, metadata, nil, nil)
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(res.Text)
	if out == "" {
		return "", fmt.Errorf("empty branch summary")
	}
	return out, nil
}

// Fork branches a new session from this one (pi's session tree): history[:keep]
// is copied into a fresh JSONL session and the abandoned suffix is summarized
// by the model. Fork never switches the source Agent; callers can explicitly
// open the returned child later once the UI is ready to replace its handle.
func (a *Agent) Fork(keep int) (string, error) {
	a.mu.Lock()
	busy, closing := a.turn.busy, a.lifecycle.closing || a.lifecycle.closed
	a.mu.Unlock()
	if busy {
		return "", fmt.Errorf("cannot fork while a turn is running")
	}
	if closing {
		return "", fmt.Errorf("cannot fork while session is closing")
	}

	oldID, sourceCfg, prefix, suffix, usage, sourceBinding, rootCtx, metadata, keep := a.snapshotForkSource(keep)
	a.mu.Lock()
	childGoal := protocol.CloneGoal(a.conversation.durable.Goal)
	a.mu.Unlock()

	// Summarization is best effort for provider errors, but cancellation of the
	// source root context is a hard stop: do not publish a child with a silently
	// missing summary after the caller has begun shutdown.
	summary := ""
	if len(suffix) > 0 {
		if s, err := a.summarizeBranchFrozen(suffix, sourceBinding, rootCtx, metadata); err == nil {
			summary = s
		} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (rootCtx != nil && rootCtx.Err() != nil) {
			return "", fmt.Errorf("summarize fork: %w", err)
		} else if isRequestJournalFailure(err) {
			// Journal admission/finish is part of the fork operation's
			// correctness boundary. Do not create a branch after either fact
			// failed, even though ordinary provider summary errors remain best
			// effort when no summary is available.
			return "", fmt.Errorf("summarize fork journal: %w", err)
		} else {
			a.logv("branch summary failed: %v", err)
		}
	}
	if rootCtx != nil {
		if err := rootCtx.Err(); err != nil {
			return "", fmt.Errorf("fork canceled: %w", err)
		}
	}

	newID := newSessionID()
	newCreatedAt := time.Now().UTC()
	if childGoal != nil {
		if childGoal.PendingObjective != "" {
			childGoal.Objective, childGoal.PendingObjective = childGoal.PendingObjective, ""
		}
		childGoal.ID = "goal-" + newID
		childGoal.Status = protocol.GoalPaused
		childGoal.Reason = "Forked goal; resume explicitly to continue."
		childGoal.TokensUsed, childGoal.ModelCalls, childGoal.RunModelCalls = 0, 0, 0
		childGoal.ActiveTimeSeconds, childGoal.TokensEstimated = 0, false
		childGoal.CreatedAt, childGoal.UpdatedAt = newCreatedAt, newCreatedAt
	}
	childCfg := sourceCfg
	childCfg.SessionID = newID
	childCfg, publish, cleanup, err := stageHistorySession(rootCtx, childCfg)
	if err != nil {
		return "", err
	}
	defer cleanup()
	childPersistence, err := openSessionPersistence(&childCfg, newID, newCreatedAt)
	if err != nil {
		return "", fmt.Errorf("open branched session: %w", err)
	}
	closeChild := func(operationErr error) error {
		closeErr := childPersistence.Close()
		if operationErr != nil {
			return errors.Join(operationErr, closeErr)
		}
		return closeErr
	}
	// The fork point can split a tool_call↔result pair (keep may land between
	// an assistant tool_calls message and its results); sanitize the frozen
	// child history so its first provider request is valid.
	branch := buildForkBranch(prefix, summary, oldID, keep, newCreatedAt)
	if summary != "" {
		index := 0
		if len(prefix) > 0 && prefix[0].Role == messages.RoleSystem {
			index = 1
		}
		branch[index].SourceOutputs = collectOutputReferences(suffix)
	}
	branch, err = copyHistory(rootCtx, a.persistenceHandle(), childPersistence, branch)
	if err != nil {
		return "", closeChild(err)
	}

	if _, err := childPersistence.CommitEvents("fork-"+newID, session.SessionImported{
		SessionID: newID, FormatVersion: session.SchemaVersion, Source: "fork", OriginalPath: oldID,
		ImportedAt: newCreatedAt, ParentID: oldID, BranchPoint: keep, BranchSummary: summary,
	}); err != nil {
		return "", closeChild(fmt.Errorf("persist branch metadata: %w", err))
	}
	if err := childPersistence.InitializeHistory(rootCtx, branch, "fork-"+newID); err != nil {
		return "", closeChild(fmt.Errorf("persist branch history: %w", err))
	}
	if err := childPersistence.persistUsage(usage); err != nil {
		return "", closeChild(fmt.Errorf("persist branch usage: %w", err))
	}
	if err := childPersistence.PersistGoal(childGoal); err != nil {
		return "", closeChild(fmt.Errorf("persist branch goal: %w", err))
	}
	if sourceCfg.NoSessionPersistence {
		if err := retainMemoryPersistence(a.memorySessionCatalog(), childPersistence); err != nil {
			return "", closeChild(err)
		}
	}
	if err := childPersistence.Close(); err != nil {
		return "", fmt.Errorf("close branched session: %w", err)
	}
	if err := publish(); err != nil {
		return "", fmt.Errorf("publish branched session: %w", err)
	}
	return newID, nil
}

// snapshotForkSource captures the immutable source-session state a branch needs
// under one lock: identity, config, split history spans, usage, binding, root
// context, and the request-journal metadata. keep is clamped to the history
// bounds.
func (a *Agent) snapshotForkSource(keep int) (oldID string, sourceCfg config.Config, prefix, suffix []messages.Message, usage protocol.UsageSnapshot, sourceBinding modelBinding, rootCtx context.Context, metadata requestJournalMetadata, clampedKeep int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	oldID = a.conversation.sessionID
	sourceCfg = cloneConfig(a.services.cfg)
	n := len(a.historyLocked())
	if keep < 0 || keep > n {
		keep = n
	}
	prefix = messages.Clone(a.historyLocked()[:keep])
	suffix = messages.Clone(a.historyLocked()[keep:])
	usage = a.runtimeUsageLocked()
	sourceBinding = a.modelsState.activeBinding
	rootCtx = a.lifecycle.rootCtx
	metadata = requestJournalMetadata{
		Config:           sourceCfg,
		SettingsRevision: a.sequences.settingsRev,
		ContextRevision:  a.sequences.contextRev,
		CatalogVersion:   a.sequences.catalogVersion,
		Turn:             a.sequences.turnSeq,
		Step:             a.sequences.stepSeq,
		HistoryLen:       len(a.historyLocked()),
	}
	return oldID, sourceCfg, prefix, suffix, usage, sourceBinding, rootCtx, metadata, keep
}

// buildForkBranch assembles the child history: the leading system facts, an
// injected branch-summary system message, and the kept prefix. The tool_call↔
// result boundary is sanitized so the child's first provider request is valid.
func buildForkBranch(prefix []messages.Message, summary, oldID string, branchPoint int, newCreatedAt time.Time) []messages.Message {
	prefix = prompt.SanitizeToolPairs(prefix)
	branch := make([]messages.Message, 0, len(prefix)+1)
	insert := 0
	if len(prefix) > 0 && prefix[0].Role == messages.RoleSystem {
		insert = 1
	}
	branch = append(branch, prefix[:insert]...)
	if summary != "" {
		branch = append(branch, messages.Message{
			Role: messages.RoleSystem,
			Content: fmt.Sprintf(
				"This session was branched from session %s before message %d. Work continued from here in a different direction.\n\nSummary of the abandoned direction (already tried — do not repeat unless asked):\n\n%s",
				oldID, branchPoint, summary),
			CreatedAt: newCreatedAt,
		})
	}
	branch = append(branch, prefix[insert:]...)
	for i := range branch {
		messages.EnsureID(&branch[i])
	}
	return branch
}

// copyHistory materializes source-owned image and output references before transferring
// history. Destination persistence then creates its own immutable artifacts.
func copyHistory(ctx context.Context, source historyArtifactSource, destination *sessionPersistence, history []messages.Message) ([]messages.Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	copied := messages.Clone(history)
	var sourceBlobs journal.ArtifactReader
	var targetBlobs journal.ArtifactAccess
	transferred := make(map[string]bool)
	copyArtifact := func(ref session.BlobRef) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if transferred[ref.Hash] {
			return nil
		}
		if sourceBlobs == nil {
			var err error
			sourceBlobs, err = source.historyArtifacts()
			if err != nil {
				return err
			}
			targetBlobs, err = destination.RequestArtifacts()
			if err != nil {
				return err
			}
		}
		data, err := sourceBlobs.Read(ref, session.DefaultMaxBlobBytes)
		if err != nil {
			return fmt.Errorf("copy history artifact: %w", err)
		}
		targetRef, err := targetBlobs.PutContext(ctx, data)
		if err != nil {
			return err
		}
		if targetRef.Hash != ref.Hash || targetRef.Size != ref.Size {
			return errors.New("history artifact copy changed identity")
		}
		transferred[ref.Hash] = true
		return nil
	}
	for i := range copied {
		refs := append([]messages.OutputReference(nil), copied[i].SourceOutputs...)
		if copied[i].OutputRef != nil {
			refs = append(refs, *copied[i].OutputRef)
		}
		for _, ref := range refs {
			if err := copyArtifact(session.BlobRef{Hash: ref.Hash, Size: ref.Size, MediaType: ref.MediaType}); err != nil {
				return nil, err
			}
		}
		for j := range copied[i].ImageAttachments {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			image := &copied[i].ImageAttachments[j]
			if image.BlobHash == "" {
				continue
			}
			ref := session.BlobRef{Hash: image.BlobHash, Size: image.BlobSize, MediaType: image.MediaType}
			if err := copyArtifact(ref); err != nil {
				return nil, err
			}
			image.Data = nil
		}
	}
	return copied, nil
}

// stageHistorySession keeps a partially initialized log out of archive.List.
// The sole publication is the final directory rename after all writes close.
func stageHistorySession(ctx context.Context, cfg config.Config) (config.Config, func() error, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return cfg, nil, nil, err
	}
	if cfg.NoSessionPersistence {
		return cfg, func() error { return nil }, func() {}, nil
	}
	if err := os.MkdirAll(cfg.SessionDir, 0700); err != nil {
		return cfg, nil, nil, err
	}
	staging, err := os.MkdirTemp(cfg.SessionDir, ".history-init-")
	if err != nil {
		return cfg, nil, nil, err
	}
	original := cfg.SessionDir
	cfg.SessionDir = staging
	publish := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		source := filepath.Join(staging, cfg.SessionID)
		target := filepath.Join(original, cfg.SessionID)
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("session %s already exists", cfg.SessionID)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(source, target); err != nil {
			return err
		}
		dir, err := os.Open(original)
		if err != nil {
			return err
		}
		return errors.Join(dir.Sync(), dir.Close())
	}
	return cfg, publish, func() { _ = os.RemoveAll(staging) }, nil
}

func newForkAgent(cfg *config.Config, opts Options, source historyArtifactSource, history []messages.Message) (*Agent, error) {
	ctx := opts.RootContext
	if ctx == nil {
		ctx = context.Background()
	}
	staged, publish, cleanup, err := stageHistorySession(ctx, cfg.Clone())
	if err != nil {
		return nil, err
	}
	defer cleanup()
	p, err := openSessionPersistenceModeWithParent(&staged, cfg.SessionID, time.Now().UTC(), opts.Purpose, true, string(opts.ParentSessionID))
	if err != nil {
		return nil, err
	}
	defer p.Close()
	copied, err := copyHistory(ctx, source, p, history)
	if err != nil {
		return nil, err
	}
	if err := p.InitializeHistory(ctx, copied, "fork-"+cfg.SessionID); err != nil {
		return nil, err
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		return nil, err
	}
	initial, err := archive.FromRecords(records, cfg.SessionID)
	if err != nil {
		return nil, err
	}
	if cfg.NoSessionPersistence {
		_, blobs, _, err := p.ReadSnapshot()
		if err != nil {
			return nil, err
		}
		opts.memoryResume, opts.memoryBlobs = records, blobs
	} else {
		if err := p.Close(); err != nil {
			return nil, err
		}
		if err := publish(); err != nil {
			return nil, err
		}
	}
	return newAgentWithOptions(cfg, initial, opts)
}

// Forking only borrows read access to source blobs.
type historyArtifactSource interface {
	historyArtifacts() (journal.ArtifactReader, error)
}

func (p *sessionPersistence) historyArtifacts() (journal.ArtifactReader, error) {
	return p.RequestArtifacts()
}

// Memory sessions retain their own records and child runs, shared by handles
// opened from the same catalog. Closing one Agent does not invalidate another
// handle's source. There is no process-global registry or hidden disk persistence.
type memorySessionCatalog struct {
	mu       sync.Mutex
	sessions map[string]*memorySession
}

type memorySession struct {
	snapshot *archive.Snapshot
	coding   *changes.Store
	children map[protocol.RunID]memoryRunRecords
}

func (a *Agent) memorySessionCatalog() *memorySessionCatalog {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.services.memorySessions == nil {
		a.services.memorySessions = &memorySessionCatalog{sessions: make(map[string]*memorySession)}
	}
	return a.services.memorySessions
}

func (a *Agent) retainMemorySession(c *memorySessionCatalog) error {
	snapshot, err := readMemorySession(a.persistenceHandle())
	if err != nil {
		return err
	}
	// Coding facts refer to a separate store using plain hashes, not BlobRefs.
	// Capture it after the log so every recorded reference has its object.
	savedSession := &memorySession{snapshot: snapshot, coding: a.codingStore().Clone(), children: make(map[protocol.RunID]memoryRunRecords)}
	for id, saved := range a.services.supervisor.MemoryChildren() {
		savedSession.children[id] = saved
	}
	for _, run := range a.services.supervisor.Directory().Runs() {
		run.Mu.Lock()
		if run.Fact.Child.RootSessionID != protocol.SessionID(snapshot.ID) &&
			run.Fact.Child.ParentSessionID != protocol.SessionID(snapshot.ID) {
			run.Mu.Unlock()
			continue
		}
		id, child := run.Fact.Child.Run.ID, run.Agent
		saved := memoryRunRecords{Records: append([]session.Record(nil), run.Memory...), Blobs: run.MemoryBlobs}
		run.Mu.Unlock()
		if saved.Records == nil && child != nil {
			records, artifacts, _, err := child.ReadRunRecords(context.Background())
			if err != nil {
				return err
			}
			saved.Records = records
			saved.Blobs, err = copyMemoryArtifacts(records, artifacts)
			if err != nil {
				return err
			}
		}
		if saved.Records != nil {
			savedSession.children[id] = saved
		}
	}
	c.mu.Lock()
	c.sessions[snapshot.ID] = savedSession
	c.mu.Unlock()
	return nil
}

func retainMemoryPersistence(c *memorySessionCatalog, p *sessionPersistence) error {
	snapshot, err := readMemorySession(p)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.sessions[snapshot.ID] = &memorySession{snapshot: snapshot}
	c.mu.Unlock()
	return nil
}

func readMemorySession(p *sessionPersistence) (*archive.Snapshot, error) {
	records, artifacts, _, err := p.ReadSnapshot()
	if err != nil {
		return nil, err
	}
	snapshot, err := archive.FromRecords(records, p.Identity())
	if err != nil {
		return nil, err
	}
	snapshot.Artifacts = artifacts
	return snapshot, nil
}

func copyMemoryArtifacts(records []session.Record, artifacts journal.ArtifactReader) (journal.ArtifactAccess, error) {
	blobs := journal.NewMemoryArtifacts(session.DefaultMaxBlobBytes)
	seen := make(map[string]bool)
	refType := reflect.TypeOf(session.BlobRef{})
	var copyRefs func(reflect.Value) error
	copyRefs = func(v reflect.Value) error {
		if !v.IsValid() {
			return nil
		}
		if v.Type() == refType {
			ref := v.Interface().(session.BlobRef)
			if ref.Hash == "" || seen[ref.Hash] {
				return nil
			}
			if artifacts == nil {
				return fmt.Errorf("session has no artifact source")
			}
			data, err := artifacts.Read(ref, session.DefaultMaxBlobBytes)
			if err != nil {
				return err
			}
			if _, err = blobs.PutContext(context.Background(), data); err != nil {
				return err
			}
			seen[ref.Hash] = true
			return nil
		}
		switch v.Kind() {
		case reflect.Interface, reflect.Pointer:
			if !v.IsNil() {
				return copyRefs(v.Elem())
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).IsExported() {
					if err := copyRefs(v.Field(i)); err != nil {
						return err
					}
				}
			}
		case reflect.Slice, reflect.Array:
			if v.Type().Elem().Kind() == reflect.Uint8 {
				return nil
			}
			for i := 0; i < v.Len(); i++ {
				if err := copyRefs(v.Index(i)); err != nil {
					return err
				}
			}
		case reflect.Map:
			iter := v.MapRange()
			for iter.Next() {
				if err := copyRefs(iter.Value()); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, record := range records {
		if err := copyRefs(reflect.ValueOf(record.Event)); err != nil {
			return nil, err
		}
	}
	return blobs, nil
}
