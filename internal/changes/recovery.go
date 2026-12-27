package changes

import (
	"sort"

	"ccdp/internal/session"
)

// RecoveryPoints returns the latest state of each checkpoint, newest first.
func RecoveryPoints(records []session.Record) []session.RecoveryPointRecorded {
	byID := map[string]session.RecoveryPointRecorded{}
	for _, v := range records {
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
	return out
}

// MutationsAfter keeps the first occurrence order and the last recorded
// state of each mutation, including writes lacking a confirmed post-state.
func MutationsAfter(records []session.Record, point session.RecoveryPointRecorded) []session.FileMutationRecorded {
	positions := map[string]int{}
	out := make([]session.FileMutationRecorded, 0)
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
				if pos, ok := positions[v.ID]; ok {
					out[pos] = *v
				} else {
					positions[v.ID] = len(out)
					out = append(out, *v)
				}
			}
		}
	}
	return out
}

// InverseMutationPlan reconstructs edits from the same journal snapshot used
// for checkpoint attribution. External edits remain explicit conflicts.
func (store *Store) InverseMutationPlan(records []session.Record, point session.RecoveryPointRecorded, current Snapshot, selection []string) (Plan, error) {
	mutations := MutationsAfter(records, point)
	virtual := current
	virtual.Files = map[string]File{}
	for p, f := range current.Files {
		virtual.Files[p] = f
	}
	conflicts := map[string]string{}
	conflictTargets := map[string]File{}
	if point.Before != "" {
		baseline, e := store.LoadSnapshot(point.Before)
		if e != nil {
			return Plan{}, e
		}
		points := RecoveryPoints(records)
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
				target = absent()
			}
			conflictTargets[path] = target
		}
		for n, rp := range points {
			if rp.CreatedAt.Before(point.CreatedAt) {
				continue
			}
			before, err := store.LoadSnapshot(rp.Before)
			if err != nil {
				return Plan{}, err
			}
			expected := before
			for _, m := range mutations {
				if m.CreatedAt.Before(rp.CreatedAt) || (n > 0 && !m.CreatedAt.Before(points[n-1].CreatedAt)) {
					continue
				}
				var b, after File
				if err = store.Value(m.Before, &b); err != nil {
					return Plan{}, err
				}
				existing, ok := expected.Files[m.Path]
				if !ok {
					existing = absent()
				}
				if !fileEqual(existing, b) {
					uncertain(m.Path)
				}
				if m.After == "" {
					uncertain(m.Path)
					continue
				}
				if err = store.Value(m.After, &after); err != nil {
					return Plan{}, err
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
					return Plan{}, err
				}
			}
			for _, edit := range Difference(expected, after) {
				uncertain(edit.Path)
			}
		}

	}

	for i := len(mutations) - 1; i >= 0; i-- {
		m := mutations[i]
		if m.After == "" {
			conflicts[m.Path] = "mutation has no confirmed post-state"
			continue
		}
		var before, after File
		if e := store.Value(m.Before, &before); e != nil {
			return Plan{}, e
		}
		if e := store.Value(m.After, &after); e != nil {
			return Plan{}, e
		}
		if fileEqual(before, after) {
			continue
		}
		base := Snapshot{Files: map[string]File{m.Path: after}}
		target := Snapshot{Files: map[string]File{m.Path: before}}
		p, e := store.BuildPlan(base, target, virtual)
		if e != nil {
			return Plan{}, e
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
		p.Edits = append(p.Edits, Edit{Path: path, Before: now, After: target, Conflict: reason})
	}
	return store.SelectPlan(p, selection)
}
