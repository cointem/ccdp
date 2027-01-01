package coding

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/workspace"
)

// Host defines the narrow runtime boundary needed by workspace snapshot,
// write recording, and restore orchestration.
type Host interface {
	SessionID() string
	Workspace() string
	SessionDir() string
	NoSessionPersistence() bool
	AutomaticCheckpoints() bool
	IsChild() bool
	HasPersistence() bool
	SandboxSnapshot() *sandbox.Sandbox
	TurnSeq() uint64
	HistoryClone() []messages.Message
	ReadRecords() ([]session.Record, error)
	CommitAuxiliary(transactionID string, fact session.Event) (session.CommitResult, error)
	EmitStatus(format string, args ...any)
	NextRuntimeID(prefix string) string
	ReserveWorkspaceMutation() (func(), error)
	HasActiveProcesses() bool
	HasActiveChildren(ctx context.Context) (bool, error)
	ValidateHistoryReplacement(history []messages.Message, turnID string) error
	CancelRunInputs(runID string) error
	AuthorizeWrite(ctx context.Context, cmdID protocol.CommandID, path, restorePlan string) error
	ReplaceHistory(history []messages.Message, turnID string) error
	ClearTrackedFiles()
	PublishRestored(mode, pointID string)
}

// Service owns session-scoped change snapshots, checkpointing, and restore plans.
type Service struct {
	host            Host
	mu              sync.Mutex
	sessionID       string
	store           *changes.Store
	recoveryMu      sync.Mutex
	pendingRecovery func() error
}

type restoreBinding struct {
	Point session.RecoveryPointRecorded `json:"point"`
	Mode  string                        `json:"mode"`
	Plan  changes.Plan                  `json:"plan"`
}

// New constructs a coding Service. When initialStore is non-nil (in-memory
// session restore), it is retained for sessionID.
func New(host Host, initialStore *changes.Store, sessionID string) *Service {
	s := &Service{host: host}
	if initialStore != nil {
		s.sessionID = sessionID
		s.store = initialStore
	}
	return s
}

// Store returns the session's lazily initialized changes.Store.
func (s *Service) Store() *changes.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	sid := s.host.SessionID()
	if s.store == nil || s.sessionID != sid {
		dir := ""
		if !s.host.NoSessionPersistence() {
			dir = filepath.Join(s.host.SessionDir(), sid, "coding")
		}
		s.sessionID = sid
		s.store = changes.New(dir)
	}
	return s.store
}

// Capture snapshots the current workspace excluding the session storage directory.
func (s *Service) Capture(ctx context.Context) (changes.Snapshot, error) {
	root := s.host.Workspace()
	sb := s.host.SandboxSnapshot()
	sessionDir := s.host.SessionDir()
	inventory, err := workspace.Inventory(ctx, root, sb)
	if err != nil {
		return changes.Snapshot{}, err
	}
	paths := []string{}
	for _, relpath := range inventory {
		p := filepath.Join(root, filepath.FromSlash(relpath))
		rel, err := filepath.Rel(sessionDir, p)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		paths = append(paths, relpath)
	}
	return s.Store().CapturePaths(ctx, root, paths, sb)
}

func (s *Service) CaptureRecoveryPoint(ctx context.Context, turnID, summary string, excludeMessageID ...string) (session.RecoveryPointRecorded, error) {
	before, err := s.Capture(ctx)
	if err != nil {
		return session.RecoveryPointRecorded{}, err
	}
	return s.CaptureRecoveryContext(before, turnID, summary, excludeMessageID...)
}

func (s *Service) CaptureRecoveryContext(before changes.Snapshot, turnID, summary string, excludeMessageID ...string) (session.RecoveryPointRecorded, error) {
	history := s.host.HistoryClone()
	if len(excludeMessageID) > 0 && excludeMessageID[0] != "" {
		for i, m := range history {
			if m.ID == excludeMessageID[0] {
				history = history[:i]
				break
			}
		}
	}
	hash, err := s.Store().PutValue(history)
	if err != nil {
		return session.RecoveryPointRecorded{}, err
	}
	p := session.RecoveryPointRecorded{
		ID:        s.host.NextRuntimeID("checkpoint"),
		TurnID:    turnID,
		Workspace: before.Root,
		Before:    before.ID,
		History:   hash,
		Summary:   truncateRunes(summary, 200),
		CreatedAt: time.Now().UTC(),
	}
	_, err = s.host.CommitAuxiliary(p.ID+"-captured", p)
	return p, err
}

func (s *Service) SealRecoveryPoint(ctx context.Context, p session.RecoveryPointRecorded) error {
	after, err := s.Capture(ctx)
	if err != nil {
		return err
	}
	p.After = after.ID
	_, err = s.host.CommitAuxiliary(p.ID+"-sealed", p)
	return err
}

func (s *Service) RecoveryPoints() ([]session.RecoveryPointRecorded, error) {
	r, err := s.host.ReadRecords()
	if err != nil {
		return nil, err
	}
	return changes.RecoveryPoints(r), nil
}

// BeginAutomaticCheckpoint captures or arms a lazy checkpoint for a turn.
// Capture errors stop protected turns before model tools can change files.
func (s *Service) BeginAutomaticCheckpoint(ctx context.Context, turnID, text, inputID string) (func(), error) {
	if s.host.IsChild() || !s.host.HasPersistence() {
		return func() {}, nil
	}
	full := s.host.AutomaticCheckpoints()
	history := s.host.HistoryClone()
	root := s.host.Workspace()
	if !full {
		for i, message := range history {
			if message.ID == inputID {
				history = history[:i]
				break
			}
		}
		store := s.Store()
		s.recoveryMu.Lock()
		s.pendingRecovery = func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			ws, err := filepath.EvalSymlinks(root)
			if err != nil {
				return err
			}
			hash, err := store.PutValue(history)
			if err != nil {
				return err
			}
			point := session.RecoveryPointRecorded{
				ID:        s.host.NextRuntimeID("checkpoint"),
				TurnID:    turnID,
				Workspace: ws,
				History:   hash,
				Summary:   truncateRunes(text, 200),
				CreatedAt: time.Now().UTC(),
			}
			_, err = s.host.CommitAuxiliary(point.ID+"-captured", point)
			return err
		}
		s.recoveryMu.Unlock()
		return func() {
			s.recoveryMu.Lock()
			s.pendingRecovery = nil
			s.recoveryMu.Unlock()
		}, nil
	}
	p, err := s.CaptureRecoveryPoint(ctx, turnID, text, inputID)
	if err != nil {
		return nil, err
	}
	return func() {
		if err := s.SealRecoveryPoint(ctx, p); err != nil {
			s.host.EmitStatus("checkpoint incomplete: %v", err)
		}
	}, nil
}

// BeforeWrite records optional recovery bookkeeping before a file-tool write.
// File tools already serialize their own writes; no workspace lock is needed.
func (s *Service) BeforeWrite(path string, knownBefore []byte) (func() error, error) {
	return s.RecordWriteContent(path, knownBefore)
}

func (s *Service) RecordWrite(path string) (func() error, error) {
	return s.RecordWriteContent(path, nil)
}

func (s *Service) RecordWriteContent(path string, knownBefore []byte) (func() error, error) {
	root := s.host.Workspace()
	sb := s.host.SandboxSnapshot()
	turn := fmt.Sprintf("turn-%d", s.host.TurnSeq())
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	resolved, err := sb.ResolveRead(path)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(resolved)
	suffix := filepath.Base(resolved)
	for {
		canonical, err := filepath.EvalSymlinks(parent)
		if err == nil {
			resolved = filepath.Join(canonical, suffix)
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			return nil, err
		}
		suffix = filepath.Join(filepath.Base(parent), suffix)
		parent = next
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return nil, err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return func() error { return nil }, nil
	}

	store := s.Store()
	s.recoveryMu.Lock()
	if s.pendingRecovery != nil {
		if err := s.pendingRecovery(); err != nil {
			s.recoveryMu.Unlock()
			return nil, err
		}
		s.pendingRecovery = nil
	}
	s.recoveryMu.Unlock()
	var before changes.File
	if knownBefore != nil {
		// Edit owns the path lock and already read these bytes. The recorder
		// stores that observation, rather than rereading the same content.
		info, err := os.Lstat(resolved)
		if err != nil {
			return nil, err
		}
		before, err = store.ImportFile(knownBefore, uint32(info.Mode().Perm()), "regular")
	} else {
		before, err = store.ReadFile(root, rel, sb)
	}
	if err != nil {
		return nil, err
	}
	hash, err := store.PutValue(before)
	if err != nil {
		return nil, err
	}
	m := session.FileMutationRecorded{
		ID:        s.host.NextRuntimeID("mutation"),
		Workspace: root,
		Path:      filepath.ToSlash(rel),
		Before:    hash,
		TurnID:    turn,
		CreatedAt: time.Now().UTC(),
	}
	if _, err = s.host.CommitAuxiliary(m.ID+"-before", m); err != nil {
		return nil, err
	}
	return func() error {
		after, err := store.ReadFile(root, rel, sb)
		if err != nil {
			return err
		}
		m.After, err = store.PutValue(after)
		if err != nil {
			return err
		}
		_, err = s.host.CommitAuxiliary(m.ID+"-after", m)
		return err
	}, nil
}

func (s *Service) InverseMutationPlan(point session.RecoveryPointRecorded, current changes.Snapshot, selection []string) (changes.Plan, error) {
	records, err := s.host.ReadRecords()
	if err != nil {
		return changes.Plan{}, err
	}
	return s.Store().InverseMutationPlan(records, point, current, selection)
}

// CaptureRestoreFiles reads only paths recorded by file tools when full
// snapshots were not captured, so unrelated files never block restore.
func (s *Service) CaptureRestoreFiles(ctx context.Context, point session.RecoveryPointRecorded, mode string) (changes.Snapshot, error) {
	if mode != "conversation" && point.Before != "" {
		return s.Capture(ctx)
	}
	paths := []string{}
	if mode != "conversation" {
		records, err := s.host.ReadRecords()
		if err != nil {
			return changes.Snapshot{}, err
		}
		seen := map[string]bool{}
		for _, mutation := range changes.MutationsAfter(records, point) {
			if !seen[mutation.Path] {
				seen[mutation.Path] = true
				paths = append(paths, mutation.Path)
			}
		}
	}
	return s.Store().CapturePaths(ctx, point.Workspace, paths, s.host.SandboxSnapshot())
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "…"
}
