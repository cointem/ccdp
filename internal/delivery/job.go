// Package delivery executes isolated Git candidate creation, verification,
// local index/ref publication, and remote push/PR recovery without accessing
// mutable Agent state.
package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
)

// Plan captures an immutable delivery selection and publication target.
type Plan struct {
	Root          string                 `json:"root"`
	Head          string                 `json:"head"`
	Ref           string                 `json:"ref"`
	IndexExists   bool                   `json:"index_exists"`
	IndexPath     string                 `json:"index_path"`
	OriginalIndex string                 `json:"original_index"`
	Snapshot      string                 `json:"snapshot"`
	Selected      string                 `json:"selected"`
	Paths         []string               `json:"paths"`
	Message       string                 `json:"message"`
	Remote        string                 `json:"remote"`
	RemoteURL     string                 `json:"remote_url"`
	Base          string                 `json:"base"`
	Mode          string                 `json:"mode"`
	Title         string                 `json:"title"`
	Body          string                 `json:"body"`
	Draft         bool                   `json:"draft"`
	Checks        []config.DeliveryCheck `json:"checks"`
	CreatedAt     time.Time              `json:"created_at"`
}

// Job captures one delivery plan and its narrow side-effect callbacks.
// It has no access to mutable Agent configuration, tool state, or UI state.
type Job struct {
	ID            string
	Plan          Plan
	State         session.DeliveryRecorded
	Root          string
	Policy        *sandbox.Sandbox
	Store         *changes.Store
	originalIndex []byte
	Exec          func(context.Context, string, *sandbox.Sandbox, []string, io.Reader, []string) (execution.Result, error)
	Git           func(context.Context, ...string) ([]byte, error)
	Head          func(context.Context) (string, error)
	StagedTree    func(context.Context) ([]byte, error)
	Snapshot      func(context.Context, string) (changes.Snapshot, error)
	Record        func(session.DeliveryRecorded) error
	Status        func(string, ...any)
}

func (j *Job) emitStatus(format string, args ...any) {
	if j.Status != nil {
		j.Status(format, args...)
	}
}

// Run executes or resumes the delivery pipeline from j.State.Stage.
func (j *Job) Run(ctx context.Context) (output string, err error) {
	defer func() {
		if j.State.Commit != "" && j.State.Stage != "committing" {
			if e := RemoveCandidate(j.State.Candidate); e != nil {
				output += "\nCandidate cleanup deferred: " + e.Error()
			}
		}
	}()
	if j.State.Stage == "completed" {
		b, _ := json.Marshal(j.State)
		return string(b), nil
	}
	if err = j.Store.Value(j.Plan.OriginalIndex, &j.originalIndex); err != nil {
		return "", err
	}
	if j.State.Stage == "committing" {
		if output, err = j.recoverCommit(ctx); err != nil {
			return output, err
		}
	}
	if j.State.Stage == "prepared" || j.State.Stage == "checking" || j.State.Stage == "checked" {
		if output, err = j.prepareAndCommitCandidate(ctx); err != nil {
			return output, err
		}
	}
	if j.State.Stage == "candidate_committed" || j.State.Stage == "publishing" || j.State.Stage == "recovery_required" {
		if output, err = j.publishLocal(ctx); err != nil {
			return output, err
		}
	}
	return j.publishRemote(ctx)
}

func (j *Job) recoverCommit(ctx context.Context) (string, error) {
	plan, state, root, policy := j.Plan, &j.State, j.Root, j.Policy
	var e error
	if state.Candidate == "" || state.Tree == "" {
		return "", errors.New("commit recovery record is incomplete")
	}
	if e = ValidateCandidate(state.Candidate); e != nil {
		return "", e
	}
	candidatePolicy := policy.Snapshot()
	candidatePolicy.AddDir(state.Candidate)
	query := func(args ...string) (string, error) {
		r, err := j.Exec(ctx, state.Candidate, candidatePolicy, append([]string{"git"}, args...), nil, nil)
		return strings.TrimSpace(r.Stdout), err
	}
	commit, err := query("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	tree, err := query("rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", err
	}
	parents, err := query("rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return "", err
	}
	expectedParents := commit
	if plan.Head != "" {
		expectedParents += " " + plan.Head
	}
	if commit == plan.Head || tree != state.Tree || parents != expectedParents {
		return "candidate retained at " + state.Candidate, errors.New("commit outcome cannot be safely recovered; inspect candidate before preparing again")
	}
	if _, e = j.Exec(ctx, root, policy, []string{"git", "-c", "maintenance.auto=false", "fetch", "--no-tags", "--no-write-fetch-head", state.Candidate, commit}, nil, nil); e != nil {
		return "", e
	}
	committed := *state
	committed.Commit = commit
	committed.Stage = "candidate_committed"
	if e = j.Record(committed); e != nil {
		return "", e
	}
	*state = committed
	return "", nil
}

// GitFileMode normalizes file mode bits for Git tree/index comparisons.
func GitFileMode(kind string, mode uint32) uint32 {
	if kind != "regular" {
		return 0
	}
	if mode&0100 != 0 {
		return 0755
	}
	return 0644
}

// GitHubRepository parses a GitHub host/owner/repo identifier from a Git remote URL.
func GitHubRepository(remote string) (string, error) {
	if strings.HasPrefix(remote, "git@") {
		v := strings.TrimPrefix(remote, "git@")
		host, path, ok := strings.Cut(v, ":")
		if !ok {
			return "", errors.New("invalid Git remote")
		}
		return host + "/" + strings.TrimSuffix(path, ".git"), nil
	}
	u, e := url.Parse(remote)
	if e != nil || u.Host == "" {
		return "", errors.New("PR creation requires an explicit GitHub remote URL")
	}
	return u.Host + "/" + strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git"), nil
}
