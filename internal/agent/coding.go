package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/messages"
	"ccdp/internal/session"
	"ccdp/internal/workspace"
)

type codingState struct {
	recoveryMu      sync.Mutex
	pendingRecovery func() error
	reviewMu        sync.Mutex
	pendingReviews  map[string]pendingReview
	sessionID       string
	store           *changes.Store
}

type restoreBinding struct {
	Point session.RecoveryPointRecorded `json:"point"`
	Mode  string                        `json:"mode"`
	Plan  changes.Plan                  `json:"plan"`
}

func (a *Agent) codingState() *codingState {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.services.coding == nil || a.services.coding.sessionID != a.conversation.sessionID {
		dir := ""
		if !a.services.cfg.NoSessionPersistence {
			dir = filepath.Join(a.services.cfg.SessionDir, a.conversation.sessionID, "coding")
		}
		a.services.coding = &codingState{sessionID: a.conversation.sessionID, store: changes.New(dir)}
	}
	return a.services.coding
}

func (a *Agent) captureCoding(ctx context.Context) (changes.Snapshot, error) {
	a.mu.Lock()
	root := a.services.cfg.Workspace
	sb := a.services.sandbox.Snapshot()
	sessionDir := a.services.cfg.SessionDir
	a.mu.Unlock()
	inventory, e := workspace.Inventory(ctx, root, sb)
	if e != nil {
		return changes.Snapshot{}, e
	}
	paths := []string{}
	for _, relpath := range inventory {
		p := filepath.Join(root, filepath.FromSlash(relpath))
		rel, e := filepath.Rel(sessionDir, p)
		if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		paths = append(paths, relpath)
	}
	return a.codingState().store.CapturePaths(ctx, root, paths, sb)
}

func (a *Agent) captureRecoveryPoint(ctx context.Context, turnID, summary string, excludeMessageID ...string) (session.RecoveryPointRecorded, error) {
	before, e := a.captureCoding(ctx)
	if e != nil {
		return session.RecoveryPointRecorded{}, e
	}
	return a.captureRecoveryContext(before, turnID, summary, excludeMessageID...)
}

func (a *Agent) captureRecoveryContext(before changes.Snapshot, turnID, summary string, excludeMessageID ...string) (session.RecoveryPointRecorded, error) {
	a.mu.Lock()
	history := messages.Clone(a.historyLocked())
	a.mu.Unlock()
	if len(excludeMessageID) > 0 && excludeMessageID[0] != "" {
		for i, m := range history {
			if m.ID == excludeMessageID[0] {
				history = history[:i]
				break
			}
		}
	}
	hash, e := a.codingState().store.PutValue(history)
	if e != nil {
		return session.RecoveryPointRecorded{}, e
	}
	p := session.RecoveryPointRecorded{ID: nextRuntimeID("checkpoint"), TurnID: turnID, Workspace: before.Root, Before: before.ID, History: hash, Summary: truncateRunes(summary, 200), CreatedAt: time.Now().UTC()}
	_, e = a.commitAuxiliary(p.ID+"-captured", p)
	return p, e
}

func (a *Agent) sealRecoveryPoint(ctx context.Context, p session.RecoveryPointRecorded) error {
	after, e := a.captureCoding(ctx)
	if e != nil {
		return e
	}
	p.After = after.ID
	_, e = a.commitAuxiliary(p.ID+"-sealed", p)
	return e
}

func (a *Agent) recoveryPoints() ([]session.RecoveryPointRecorded, error) {
	r, e := a.persistenceHandle().Read(session.Beginning)
	if e != nil {
		return nil, e
	}
	byID := map[string]session.RecoveryPointRecorded{}
	for _, v := range r {
		switch p := v.Event.(type) {
		case session.RecoveryPointRecorded:
			byID[p.ID] = p
		case *session.RecoveryPointRecorded:
			byID[p.ID] = *p
		}
	}
	out := make([]session.RecoveryPointRecorded, 0, len(byID))
	for _, v := range byID {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Capture errors stop protected turns before model tools can change files.
func (a *Agent) beginAutomaticCheckpoint(ctx context.Context, turnID, text, inputID string) (func(), error) {
	if a.children.childState != nil || a.persistenceHandle() == nil {
		return func() {}, nil
	}
	a.mu.Lock()
	full := a.services.cfg.AutomaticCheckpoints != nil && *a.services.cfg.AutomaticCheckpoints
	history := messages.Clone(a.historyLocked())
	root := a.services.cfg.Workspace
	a.mu.Unlock()
	if !full {
		for i, message := range history {
			if message.ID == inputID {
				history = history[:i]
				break
			}
		}
		state := a.codingState()
		state.recoveryMu.Lock()
		state.pendingRecovery = func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			workspace, err := filepath.EvalSymlinks(root)
			if err != nil {
				return err
			}
			hash, err := state.store.PutValue(history)
			if err != nil {
				return err
			}
			point := session.RecoveryPointRecorded{ID: nextRuntimeID("checkpoint"), TurnID: turnID,
				Workspace: workspace, History: hash, Summary: truncateRunes(text, 200), CreatedAt: time.Now().UTC()}
			_, err = a.commitAuxiliary(point.ID+"-captured", point)
			return err
		}
		state.recoveryMu.Unlock()
		return func() {
			state.recoveryMu.Lock()
			state.pendingRecovery = nil
			state.recoveryMu.Unlock()
		}, nil
	}
	p, e := a.captureRecoveryPoint(ctx, turnID, text, inputID)
	if e != nil {
		return nil, e
	}
	return func() {
		if e := a.sealRecoveryPoint(ctx, p); e != nil {
			a.emitStatus("checkpoint incomplete: %v", e)
		}
	}, nil
}

// Optional recovery bookkeeping is independent from file-tool matching.
// File tools already serialize their own writes; no workspace lock is needed.
func (a *Agent) beforeCodingWrite(path string, knownBefore []byte) (func() error, error) {
	return a.recordCodingWriteContent(path, knownBefore)
}

func (a *Agent) recordCodingWrite(path string) (func() error, error) {
	return a.recordCodingWriteContent(path, nil)
}

func (a *Agent) recordCodingWriteContent(path string, knownBefore []byte) (func() error, error) {
	a.mu.Lock()
	root := a.services.cfg.Workspace
	sb := a.services.sandbox.Snapshot()
	turn := fmt.Sprintf("turn-%d", a.sequences.turnSeq)
	a.mu.Unlock()
	root, e := filepath.EvalSymlinks(root)
	if e != nil {
		return nil, e
	}
	resolved, e := sb.ResolveRead(path)
	if e != nil {
		return nil, e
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
	rel, e := filepath.Rel(root, resolved)
	if e != nil {
		return nil, e
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return func() error { return nil }, nil
	}

	store := a.codingState().store
	state := a.codingState()
	state.recoveryMu.Lock()
	if state.pendingRecovery != nil {
		if err := state.pendingRecovery(); err != nil {
			state.recoveryMu.Unlock()
			return nil, err
		}
		state.pendingRecovery = nil
	}
	state.recoveryMu.Unlock()
	var before changes.File
	if knownBefore != nil {
		// Edit owns the path lock and already read these bytes. The recorder
		// stores that observation, rather than rereading the same content.
		info, err := os.Lstat(resolved)
		if err != nil {
			return nil, err
		}
		before, e = store.ImportFile(knownBefore, uint32(info.Mode().Perm()), "regular")
	} else {
		before, e = store.ReadFile(root, rel, sb)
	}
	if e != nil {
		return nil, e
	}
	hash, e := store.PutValue(before)
	if e != nil {
		return nil, e
	}
	m := session.FileMutationRecorded{ID: nextRuntimeID("mutation"), Workspace: root, Path: filepath.ToSlash(rel), Before: hash, TurnID: turn, CreatedAt: time.Now().UTC()}
	if _, e = a.commitAuxiliary(m.ID+"-before", m); e != nil {
		return nil, e
	}
	return func() error {
		after, e := store.ReadFile(root, rel, sb)
		if e != nil {
			return e
		}
		m.After, e = store.PutValue(after)
		if e != nil {
			return e
		}
		_, e = a.commitAuxiliary(m.ID+"-after", m)
		workspace.Invalidate(root)
		return e
	}, nil
}

func (a *Agent) mutationsAfter(point session.RecoveryPointRecorded) (map[string]session.FileMutationRecorded, []string, error) {
	records, e := a.persistenceHandle().Read(session.Beginning)
	if e != nil {
		return nil, nil, e
	}
	mutations := map[string]session.FileMutationRecorded{}
	order := []string{}
	found := false
	for _, r := range records {
		event := r.Event
		switch v := event.(type) {
		case session.RecoveryPointRecorded:
			event = &v
		case session.FileMutationRecorded:
			event = &v
		}
		switch v := event.(type) {
		case *session.RecoveryPointRecorded:
			if v.ID == point.ID {
				found = true
			}
		case *session.FileMutationRecorded:
			if found && v.Workspace == point.Workspace {
				if _, ok := mutations[v.ID]; !ok {
					order = append(order, v.ID)
				}
				mutations[v.ID] = *v
			}
		}
	}
	return mutations, order, nil
}

func (a *Agent) inverseMutationPlan(point session.RecoveryPointRecorded, current changes.Snapshot, selection []string) (changes.Plan, error) {
	store := a.codingState().store
	mutations, order, e := a.mutationsAfter(point)
	if e != nil {
		return changes.Plan{}, e
	}
	virtual := current
	virtual.Files = map[string]changes.File{}
	for p, f := range current.Files {
		virtual.Files[p] = f
	}
	conflicts := map[string]string{}
	conflictTargets := map[string]changes.File{}
	if point.Before != "" {
		baseline, e := store.LoadSnapshot(point.Before)
		if e != nil {
			return changes.Plan{}, e
		}
		points, e := a.recoveryPoints()
		if e != nil {
			return changes.Plan{}, e
		}
		// Only full snapshots bound snapshot attribution intervals. A lazy
		// file-tool checkpoint must not hide mutations in a full interval.
		fullPoints := points[:0]
		for _, rp := range points {
			if rp.Before != "" {
				fullPoints = append(fullPoints, rp)
			}
		}
		points = fullPoints
		uncertain := func(path string) {
			conflicts[path] = "unattributed change (external command or concurrent edit); choose explicitly"
			target, ok := baseline.Files[path]
			if !ok {
				target = changes.File{Kind: "absent"}
			}
			conflictTargets[path] = target
		}
		for n, rp := range points {
			if rp.CreatedAt.Before(point.CreatedAt) {
				continue
			}
			before, err := store.LoadSnapshot(rp.Before)
			if err != nil {
				return changes.Plan{}, err
			}
			expected := before
			for _, id := range order {
				m := mutations[id]
				if m.CreatedAt.Before(rp.CreatedAt) || (n > 0 && !m.CreatedAt.Before(points[n-1].CreatedAt)) {
					continue
				}
				var b, after changes.File
				if err = store.Value(m.Before, &b); err != nil {
					return changes.Plan{}, err
				}
				existing, ok := expected.Files[m.Path]
				if !ok {
					existing = changes.File{Kind: "absent"}
				}
				if existing.Kind != b.Kind || existing.Digest != b.Digest || existing.Mode != b.Mode {
					uncertain(m.Path)
				}
				if m.After == "" {
					uncertain(m.Path)
					continue
				}
				if err = store.Value(m.After, &after); err != nil {
					return changes.Plan{}, err
				}
				if after.Kind == "absent" {
					delete(expected.Files, m.Path)
				} else {
					expected.Files[m.Path] = after
				}
			}
			after := current
			afterID := rp.After
			// An unsealed manual checkpoint ends at the next newer full
			// checkpoint, not at today's workspace state.
			if afterID == "" && n > 0 {
				afterID = points[n-1].Before
			}
			if afterID != "" {
				after, err = store.LoadSnapshot(afterID)
				if err != nil {
					return changes.Plan{}, err
				}
			}
			for _, edit := range changes.Difference(expected, after) {
				uncertain(edit.Path)
			}
		}

	}

	for i := len(order) - 1; i >= 0; i-- {
		m := mutations[order[i]]
		if m.After == "" {
			conflicts[m.Path] = "mutation has no confirmed post-state"
			continue
		}
		var before, after changes.File
		if e = store.Value(m.Before, &before); e != nil {
			return changes.Plan{}, e
		}
		if e = store.Value(m.After, &after); e != nil {
			return changes.Plan{}, e
		}
		if before.Kind == after.Kind && before.Mode == after.Mode && before.Digest == after.Digest {
			continue
		}
		base := changes.Snapshot{Files: map[string]changes.File{m.Path: after}}
		target := changes.Snapshot{Files: map[string]changes.File{m.Path: before}}
		p, e := store.BuildPlan(base, target, virtual)
		if e != nil {
			return changes.Plan{}, e
		}
		for _, v := range p.Edits {
			if v.Conflict != "" {
				conflicts[v.Path] = v.Conflict
				conflictTargets[v.Path] = v.After
			} else if v.After.Kind == "absent" {
				delete(virtual.Files, v.Path)
			} else {
				virtual.Files[v.Path] = v.After
			}
		}
	}
	p, e := store.BuildPlan(current, virtual, current)
	if e != nil {
		return p, e
	}
	for path, reason := range conflicts {
		now := current.Files[path]
		if now.Kind == "" {
			now.Kind = "absent"
		}
		target, ok := conflictTargets[path]
		if !ok {
			target = now
		}
		filtered := p.Edits[:0]
		for _, edit := range p.Edits {
			if edit.Path != path {
				filtered = append(filtered, edit)
			}
		}
		p.Edits = filtered
		p.Edits = append(p.Edits, changes.Edit{Path: path, Before: now, After: target, Conflict: reason})
	}
	return store.SelectPlan(p, selection)
}

// File-only restore reads only paths recorded by file tools. Unrelated files
// (including large or unreadable files) never become restore prerequisites.
func (a *Agent) captureRestoreFiles(ctx context.Context, point session.RecoveryPointRecorded, mode string) (changes.Snapshot, error) {
	if mode != "conversation" && point.Before != "" {
		return a.captureCoding(ctx)
	}
	paths := []string{}
	if mode != "conversation" {
		mutations, _, err := a.mutationsAfter(point)
		if err != nil {
			return changes.Snapshot{}, err
		}
		seen := map[string]bool{}
		for _, mutation := range mutations {
			if !seen[mutation.Path] {
				seen[mutation.Path] = true
				paths = append(paths, mutation.Path)
			}
		}
	}
	a.mu.Lock()
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	return a.codingState().store.CapturePaths(ctx, point.Workspace, paths, policy)
}
