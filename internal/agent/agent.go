package agent

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"ccdp/internal/events"
	"ccdp/internal/hooks"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/sessionview"
)

// Agent composes session services and the command owner. Business transitions
// enter through typed owner messages; construction initializes these values
// exclusively before publication. mu protects read views and producer inboxes.
type Agent struct {
	persistenceFault   atomic.Pointer[error]
	publishedSnapshot  atomic.Pointer[protocol.SessionView]
	snapshotProjection snapshotProjection
	services           sessionServices
	owner              *sessionOwner
	conversation       conversationState
	lifecycle          sessionLifecycle
	turn               turnLifecycleData
	decisions          approvalState
	capabilities       capabilityState
	discovery          toolDiscoveryData
	modelsState        modelState
	budget             budgetState
	turnMemory         turnMemoryState
	sequences          seqState
	inbox              dedupState
	publications       watchState
	children           childRuntimeBindings

	constructionComplete     bool   // immutable once the constructor returns
	configuredModel          string // launch model, independent of the active selection
	catalogNotificationsDone <-chan struct{}
	memorySessions           *memorySessionCatalog
	memoryHistoryDone        chan struct{}
	memoryHistoryCancel      context.CancelFunc
	memoryHistoryAutomatic   bool
	memoryHistoryRunning     bool
	memoryHistoryAttempt     time.Time
	finalization             *childFinalization // admission shares the close boundary under mu
	streamEpoch              string
	transcript               *sessionview.Transcript
	views                    *sessionview.Hub // owner access only

	// Readers observe config, catalog and policy from the same published generation.
	settingsCommitMu sync.RWMutex
	mu               sync.Mutex

	toolUses            int
	toolsTokensEstimate int
	publishedCatalog    struct{ catalog, settings, tools uint64 } // owner access only
	historyTokenCache   struct {
		first  *messages.Message
		prefix []int
	}
	trace   *os.File
	traceMu sync.Mutex
}

// syncHookContext keeps hook payloads and execution policy aligned with the
// published agent state after mode, workspace, sandbox or session changes.
func (a *Agent) syncHookContext() {
	a.mu.Lock()
	sessionID, ws := a.conversation.sessionID, a.services.cfg.Workspace
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	a.services.hooks.SetSandbox(policy)
	a.services.hooks.SetContext(sessionID, ws, string(a.services.perms.CurrentMode()))
}

// Usage returns a snapshot of the session's token accounting.
func (a *Agent) Usage() protocol.UsageSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runtimeUsageLocked()
}

// ToolUses returns how many tool calls reached execution this session.
func (a *Agent) ToolUses() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.toolUses
}

// SessionID returns the session identifier.
func (a *Agent) SessionID() string { return a.conversation.sessionID }

// WorkspaceLabel returns the absolute workspace path.
func (a *Agent) WorkspaceLabel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.services.cfg.Workspace
}

// SessionDir returns the directory where sessions are persisted.
func (a *Agent) SessionDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.services.cfg.SessionDir
}

// currentSandbox returns the sandbox in use. The pointer is swapped by
// SetWorkspace (UI goroutine), so tools and turn goroutines must not read the
// field directly.
func (a *Agent) currentSandbox() *sandbox.Sandbox {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.services.sandbox
}

func newSessionID() string {
	// Session IDs are also directory names and can be generated concurrently
	// by independent processes. A cryptographically random base32 value avoids
	// the microsecond timestamp collisions of the old format without adding a
	// process-local counter that would still collide across processes.
	return cryptorand.Text()
}

func (a *Agent) ensureRun() {
	a.mu.Lock()
	started := a.lifecycle.runStartedFlag
	closed := a.lifecycle.closed || a.lifecycle.closing
	a.mu.Unlock()
	if !started && !closed {
		go a.Run()
	}
}

// Context is the root cancellation context owned by the runtime. It is
// read-only to consumers; cancellation is performed by Interrupt/Close.
func (a *Agent) Context() context.Context { return a.lifecycle.rootCtx }

// Done closes when Close has completed all runtime-owned work and resources.
func (a *Agent) Done() <-chan struct{} { return a.lifecycle.closeDone }

// Close is idempotent and joins the runtime before closing providers and
// session resources. The external Event channel is deliberately not closed:
// its caller owns that channel and may use it for more than one adapter.
func (a *Agent) Close() { _ = a.CloseContext(context.Background()) }

// CloseContext cancels all turn/approval work, waits for it to stop, and then
// releases session resources. A context deadline reports a cleanup error while
// preserving the idempotent close state; a second CloseContext observes the
// same result.
func (a *Agent) CloseContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.lifecycle.closeOnce.Do(func() { go a.closeAsync() })
	select {
	case <-a.lifecycle.closeDone:
		return a.lifecycle.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Agent) closeAsync() {
	// Root cancellation is concurrency-safe and independent of the owner.
	// It reaches blocked provider/tool work even while a durable commit waits.
	if a.lifecycle.rootCancel != nil {
		a.lifecycle.rootCancel()
	}
	go a.Run() // also covers Close before the first Run/Submit
	started := make(chan struct{})
	a.owner.control <- closeStarted{done: started}
	<-started

	a.pauseGoalFromWorker("session closed; resume the goal to continue")
	if a.services.supervisorOwner && a.services.supervisor != nil {
		a.services.supervisor.close()
	}
	// Drain any synchronous command already in progress before releasing its
	// resources. Keep the loop alive during cleanup and child outbox settlement.
	ready := make(chan struct{})
	a.owner.control <- finalizeBarrier{ready: ready}
	<-ready
	a.lifecycle.turnWG.Wait()
	a.lifecycle.operationWG.Wait()
	if a.memoryHistoryDone != nil {
		<-a.memoryHistoryDone
	}
	// Every worker enqueues completion before releasing its reservation. A
	// second FIFO barrier drains those messages, including terminal publication,
	// while closing prevents them from admitting replacement work.
	settled := make(chan struct{})
	a.owner.control <- finalizeBarrier{ready: settled}
	<-settled
	a.finishClose()
	close(a.owner.stop)
	<-a.owner.done
	close(a.lifecycle.closeDone)
}

func (a *Agent) finishClose() {
	var closeErr error
	// rootCtx is canceled before this method runs, so lifecycle hooks must use
	// an independent, bounded cleanup context.  A hung hook must not turn Close
	// into an unbounded wait or make the later owner releases unreachable.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cleanupCancel()
	if a.catalogNotificationsDone != nil {
		<-a.catalogNotificationsDone
	}
	a.services.evbus.Emit(events.TopicSessionDisposed, events.SessionEvent{ID: a.conversation.sessionID})
	if hookOut := a.runHookWithJournal(cleanupCtx, hooks.EventSessionEnd, func(hookCtx context.Context) hooks.Output {
		return a.services.hooks.SessionEnd(hookCtx)
	}); hookOut.Decision == hooks.DecisionDeny || hookOut.Decision == hooks.DecisionBlock {
		if hookOut.Reason != "" {
			closeErr = errors.Join(closeErr, fmt.Errorf("session end hook: %s", hookOut.Reason))
		}
	}
	if hookOut := a.runHookWithJournal(cleanupCtx, hooks.EventStop, func(hookCtx context.Context) hooks.Output {
		return a.services.hooks.Stop(hookCtx)
	}); hookOut.Decision == hooks.DecisionDeny || hookOut.Decision == hooks.DecisionBlock {
		if hookOut.Reason != "" {
			closeErr = errors.Join(closeErr, fmt.Errorf("stop hook: %s", hookOut.Reason))
		}
	}
	if a.services.mcp != nil {
		if err := a.services.mcp.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("MCP close: %w", err))
		}
	}
	if a.services.resources != nil && a.services.resources.Processes != nil {
		if err := a.services.resources.Processes.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("processes close: %w", err))
		}
	}
	a.captureChildResult()
	if a.services.resources != nil {
		if err := a.services.resources.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("resources close: %w", err))
		}
	}
	outcome := "success"
	if closeErr != nil {
		outcome = "error"
	}
	closedFact := make(chan error, 1)
	a.owner.control <- sessionClosingPrepared{outcome: outcome, result: closedFact}
	if err := <-closedFact; err != nil {
		closeErr = errors.Join(closeErr, fmt.Errorf("session close fact: %w", err))
	}
	closeErr = errors.Join(closeErr, a.finalizeChildOutbox(closeErr))
	writerClosed := make(chan error, 1)
	a.owner.control <- writerCloseRequested{result: writerClosed}
	if err := <-writerClosed; err != nil {
		closeErr = errors.Join(closeErr, fmt.Errorf("persistence close: %w", err))
	}
	a.closeTrace()
	if err := cleanupCtx.Err(); err != nil {
		closeErr = errors.Join(closeErr, fmt.Errorf("cleanup deadline: %w", err))
	}

	finished := make(chan struct{})
	a.owner.control <- closeFinished{err: closeErr, done: finished}
	<-finished
	a.closeWatchers()
}

// The owner and journal share this one raw replay.State. Recovery-only tool
// results are a read view until the next explicit conversation commit; they
// never mutate raw tool facts or authorize replaying a side effect.
func (a *Agent) historyLocked() []messages.Message {
	if a.conversation.recoveryHistory != nil && a.conversation.recoveryBase <= len(a.conversation.durable.History) {
		length := len(a.conversation.durable.History)
		if a.conversation.recoveryView == nil || a.conversation.recoveryLength != length {
			a.conversation.recoveryView = append(a.conversation.recoveryHistory[:len(a.conversation.recoveryHistory):len(a.conversation.recoveryHistory)], a.conversation.durable.History[a.conversation.recoveryBase:]...)
			a.conversation.recoveryLength = length
		}
		return a.conversation.recoveryView
	}
	a.conversation.recoveryView = nil
	return a.conversation.durable.History
}

func sessionUsage(u protocol.UsageSnapshot) session.Usage {
	return session.Usage{InputTokens: int64(u.InputTokens), OutputTokens: int64(u.OutputTokens), CachedTokens: int64(u.CachedTokens), TurnCount: int64(u.TurnCount), TotalTokens: int64(u.InputTokens) + int64(u.OutputTokens), Cache: u.Cache}
}

func (a *Agent) runtimeUsageLocked() protocol.UsageSnapshot {
	u, err := usageFromSession(a.conversation.durable.Usage)
	if err != nil {
		panic(err)
	} // constructor and checked accounting reject unrepresentable counters
	return u
}
