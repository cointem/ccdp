package agent

import (
	"context"
	"os"
	"slices"

	"ccdp/internal/fsops"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/permissions"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
)

// Only the leading local reads up to MaxParallelTools can start early. Each
// retains its slot until the ordinary scheduler joins it at the same index.
type earlyReads struct {
	cancel context.CancelFunc
	items  []*earlyRead
}

type earlyRead struct {
	call    llm.ToolCall
	done    chan struct{}
	policy  capabilityPolicyVersion
	path    string
	version fsops.Version
	result  tools.Result
	ok      bool
}

func (r *earlyReads) discard() {
	if r.cancel != nil {
		r.cancel()
		for _, item := range r.items {
			<-item.done
		}
		*r = earlyReads{}
	}
}

func (r *earlyReads) observe(parent context.Context, a *Agent, step stepRuntime) func(llm.ToolCall) {
	r.discard()
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	remaining := step.cfg.MaxParallelTools
	return func(call llm.ToolCall) {
		if remaining <= 0 || ctx.Err() != nil {
			return
		}
		tool, _ := step.toolLease.Get(call.Function.Name)
		switch tool.(type) {
		case *tools.ReadTool, *tools.GlobTool, *tools.RgTool, *tools.LSTool:
		default:
			remaining = 0
			return
		}
		if !slices.ContainsFunc(step.tools, func(t llm.ToolDef) bool { return t.Function.Name == call.Function.Name }) ||
			slices.ContainsFunc(r.items, func(x *earlyRead) bool { return x.call.ID == call.ID }) {
			remaining = 0
			return
		}
		remaining--
		item := &earlyRead{call: call, done: make(chan struct{})}
		r.items = append(r.items, item)
		go item.run(ctx, a, step, tool)
	}
}

func (r *earlyReads) confirmed(res llm.StreamResult) []*earlyRead {
	for i, item := range r.items {
		if res.FinishReason == "length" || i >= len(res.ToolCalls) || item.call != res.ToolCalls[i] {
			r.discard()
			break
		}
	}
	return r.items
}

func (a *Agent) earlyReadAllowed(revision uint64, name string) bool {
	a.mu.Lock()
	_, custom := a.discovery.customPerms[name]
	current := a.sequences.settingsRev == revision
	a.mu.Unlock()
	return current && !custom && a.children.childState == nil && a.toolExecutionError() == nil &&
		!a.services.hooks.Has(hooks.EventPreToolUse)
}

func (r *earlyRead) run(ctx context.Context, a *Agent, step stepRuntime, tool tools.Tool) {
	defer close(r.done)
	// A failed optimization must fall back to the normal invocation boundary.
	defer func() {
		if recover() != nil {
			r.ok = false
		}
	}()
	tctx := r.prepare(ctx, a, step, tool)
	if tctx == nil {
		return
	}
	var err error
	// Keep read authority private until the committed output is projected.
	tctx.ObserveRead = func(path string, v fsops.Version) { r.path, r.version = path, v }
	if _, read := tool.(*tools.ReadTool); !read {
		r.path, r.version, err = readTarget(tctx)
		if err != nil {
			return
		}
	}
	r.result, err = tool.Execute(tctx, tctx.Args)
	r.ok = err == nil && ctx.Err() == nil && r.path != ""
}

// Snapshot authorization under the settings lock, then release it before I/O.
func (r *earlyRead) prepare(ctx context.Context, a *Agent, step stepRuntime, tool tools.Tool) *tools.Context {
	calls, err := tooling.DecodeCalls([]llm.ToolCall{r.call})
	if err != nil {
		return nil
	}
	tc := calls[0]
	tc.Arguments, err = step.toolLease.PrepareArguments(tc.Name, tc.Arguments)
	if err != nil || !a.goalWorkAllowed() {
		return nil
	}
	if _, requested := tc.Arguments["requested_capabilities"]; requested {
		return nil
	}
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	if !a.earlyReadAllowed(step.settingsRev, tc.Name) || ctx.Err() != nil {
		return nil
	}
	if decision, _ := a.services.perms.Check(tc.Name, tc.Arguments, permissions.KindRead); decision != permissions.DecisionAllow {
		return nil
	}
	sb, missing, version, err := a.toolCapabilityPolicy(tc, tool)
	if err != nil || len(missing) > 0 || !a.capabilityApprovalCurrent(version) {
		return nil
	}
	r.policy = version
	tctx := a.services.resources.Context(ctx, step.cfg.Workspace, sb)
	tctx.Args = tc.Arguments
	tctx.Timeout = step.cfg.BashTimeout()
	tctx.OutputLimit = step.cfg.MaxResultSizeBytes
	return tctx
}

func readTarget(ctx *tools.Context) (string, fsops.Version, error) {
	raw := tools.StringArg(ctx.Args, "file_path", tools.StringArg(ctx.Args, "path", ""))
	if raw == "" {
		raw = ctx.WorkingDir
	}
	path, err := ctx.ResolveRead(raw)
	if err != nil {
		return "", fsops.Version{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fsops.Version{}, err
	}
	return path, fsops.FromInfo(info), nil
}

func (a *Agent) reuseRead(j toolJournalContext, ctx *tools.Context) (tools.Result, bool) {
	if j.program || j.callIndex >= len(j.reads) {
		return tools.Result{}, false
	}
	r := j.reads[j.callIndex]
	if ctx != nil && ctx.Context != nil {
		select {
		case <-r.done:
		case <-ctx.Context.Done():
			return tools.Result{}, false
		}
	} else {
		<-r.done
	}
	if !r.ok || !a.earlyReadAllowed(j.policyRevision, r.call.Function.Name) || !a.capabilityApprovalCurrent(r.policy) {
		return tools.Result{}, false
	}
	path, v, err := readTarget(ctx)
	if err != nil || path != r.path || v != r.version {
		return tools.Result{}, false
	}
	if r.call.Function.Name == "Read" && ctx.ObserveRead != nil {
		ctx.ObserveRead(path, v)
	}
	return r.result, true
}
