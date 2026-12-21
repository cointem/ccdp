package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
)

func TestSettingsPublishHookSandbox(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("hook execution requires the macOS Seatbelt backend")
	}
	for _, entry := range []string{"immediate", "reload"} {
		t.Run(entry, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "hook-policy-publication")
			blocked := filepath.Join(cfg.Workspace, "hook-output")
			if err := os.Mkdir(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(blocked, "marker")
			cfg.Hooks = hooks.Config{
				hooks.EventPreToolUse: {{Command: formatExternalCommand([]string{"touch", marker})}},
			}
			cfg.TrustStore = config.NewTrustStore(filepath.Join(t.TempDir(), "project-trust.json"))
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)

			setDenied := func(dirs []string) {
				t.Helper()
				cmd := protocol.Command{
					ID: protocol.CommandID(nextRuntimeID("hook-policy")), Type: protocol.CommandSetSandboxPolicy,
					SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
						NetworkAccess: cfg.NetworkAccess, DisallowedDirectories: dirs,
					}},
				}
				if entry == "reload" {
					data, err := json.Marshal(map[string]any{"disallowed_directories": dirs})
					if err != nil {
						t.Fatal(err)
					}
					settingsDir := filepath.Join(cfg.Workspace, ".ccdp")
					if err := os.MkdirAll(settingsDir, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), data, 0600); err != nil {
						t.Fatal(err)
					}
					cmd.Type, cmd.SandboxPolicy, cmd.Reload = protocol.CommandReloadSettings, nil, &protocol.ReloadCommand{}
				}
				receipt := submitTestCommand(t, a, cmd)
				if receipt.Status == protocol.ReceiptScheduled {
					receipt = waitFormalCommandReceipt(t, a, cmd.ID)
				}
				if receipt.Rejected() {
					t.Fatalf("policy publication: %+v", receipt)
				}
			}

			if _, err := a.services.sandbox.ResolveWrite(marker); err != nil {
				t.Fatalf("initial policy: %v", err)
			}
			// Tighten before launching a hook: executing a subprocess records the
			// session witness that deliberately prevents later policy tightening.
			setDenied([]string{blocked})
			if _, err := a.services.sandbox.ResolveWrite(marker); err == nil {
				t.Fatal("published sandbox still permits the denied path")
			}
			result := a.services.hooks.PreToolUse(context.Background(), "Read", nil)
			if result.Decision != hooks.DecisionDeny {
				t.Fatalf("hook did not use the tightened policy: %+v", result)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("hook wrote the denied path: stat=%v, result=%+v", err, result)
			}

			setDenied([]string{})
			if _, err := a.services.sandbox.ResolveWrite(marker); err != nil {
				t.Fatalf("widened sandbox still denies the path: %v", err)
			}
			result = a.services.hooks.PreToolUse(context.Background(), "Read", nil)
			if result.Decision != hooks.DecisionNone {
				t.Fatalf("hook did not use the widened policy: %+v", result)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("hook failed to write after widening: %v, result=%+v", err, result)
			}
		})
	}
}

func TestSettingsDrainKeepsOwnerResponsiveAndPreservesQueuedRevision(t *testing.T) {
	a := newRuntimeAgent(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	var enteredOnce sync.Once
	a.mu.Lock()
	a.capabilities.capabilityGrants["test"] = protocol.CapabilityRequest{Kind: "network", Access: "outbound"}
	a.turn.turnCancel = func() { enteredOnce.Do(func() { close(entered) }) }
	a.lifecycle.turnWG.Add(1)
	a.mu.Unlock()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(a.lifecycle.turnWG.Done) }
	defer release()
	sid := protocol.SessionID(a.SessionID())
	revoked := make(chan protocol.Receipt, 1)
	go func() {
		r, _ := a.Submit(ctx, protocol.Command{ID: "drain", SessionID: sid, Type: protocol.CommandRevokeCapabilities, RevokeCapabilities: &protocol.RevokeCapabilities{All: true}})
		revoked <- r
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("drain did not start")
	}
	view, _ := a.Snapshot(ctx)
	effort := "high"
	queued := make(chan protocol.Receipt, 1)
	go func() {
		r, _ := a.Submit(ctx, protocol.Command{ID: "after-drain", SessionID: sid, ExpectedRevision: view.Revision.LogSeq, Type: protocol.CommandSetGeneration, Generation: &protocol.SetGeneration{ReasoningEffort: &effort}})
		queued <- r
	}()
	receipt, err := a.Submit(ctx, protocol.Command{ID: "interrupt-drain", SessionID: sid, Type: protocol.CommandInterrupt})
	if err != nil || receipt.Rejected() {
		t.Fatalf("owner blocked during resource drain: %+v %v", receipt, err)
	}
	select {
	case <-revoked:
		t.Fatal("revocation completed before worker exit")
	default:
	}
	release()
	select {
	case r := <-revoked:
		if r.Rejected() {
			t.Fatalf("revocation: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("revocation did not settle")
	}
	select {
	case r := <-queued:
		if !r.Rejected() || r.Error == nil || r.Error.Code != protocol.ErrorStaleRevision {
			t.Fatalf("queued settings rebased their expected revision: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("queued settings lost")
	}
}

// TestGenerationSettingsApplyWhileBusy covers the reasoning effort/verbosity
// dimension: a change submitted mid-turn applies to live config immediately and
// stages nothing, because the running step already froze its own generation.
func TestGenerationSettingsApplyWhileBusy(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.turn.busy = true
	ag.mu.Unlock()

	effort, verbosity := "max", "low"
	receipt := ag.applyCommand(protocol.Command{
		ID: "busy-generation", SessionID: protocol.SessionID(ag.SessionID()),
		Type:       protocol.CommandSetGeneration,
		Generation: &protocol.SetGeneration{ReasoningEffort: &effort, Verbosity: &verbosity},
	})
	if receipt.Rejected() || receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("generation while busy = %+v, want applied", receipt)
	}
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.services.cfg.ReasoningEffort != "max" || ag.services.cfg.Verbosity != "low" {
		t.Fatalf("generation did not apply immediately: effort=%q verbosity=%q", ag.services.cfg.ReasoningEffort, ag.services.cfg.Verbosity)
	}
}

// TestPermissionAppliesImmediatelyWhileBusy covers the discrete-decision lane:
// each permission change mid-turn applies to live state at once, and a second
// change simply overwrites the first rather than staging a supersession candidate.
func TestPermissionAppliesImmediatelyWhileBusy(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.turn.busy = true
	ag.mu.Unlock()
	sid := protocol.SessionID(ag.SessionID())

	first := ag.applyCommand(protocol.Command{ID: "perm-accept", SessionID: sid,
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}})
	if first.Rejected() || first.Status != protocol.ReceiptApplied {
		t.Fatalf("first permission change = %+v, want applied", first)
	}
	second := ag.applyCommand(protocol.Command{ID: "perm-auto", SessionID: sid,
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeAuto)}}})
	if second.Rejected() || second.Status != protocol.ReceiptApplied {
		t.Fatalf("second permission change = %+v, want applied", second)
	}

	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.services.cfg.PermissionMode != string(permissions.ModeAuto) {
		t.Fatalf("live mode did not track the last change: %s", ag.services.cfg.PermissionMode)
	}
	if ag.services.perms.CurrentMode() != permissions.ModeAuto {
		t.Fatalf("permission manager not synced to live mode: %s", ag.services.perms.CurrentMode())
	}
}

func TestPermissionIdleApply(t *testing.T) {
	ag := newRuntimeAgent(t)
	sid := protocol.SessionID(ag.SessionID())
	receipt := ag.applyCommand(protocol.Command{ID: "perm-accept-idle", SessionID: sid,
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}})
	if receipt.Rejected() || receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("idle permission change = %+v, want applied", receipt)
	}
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.services.cfg.PermissionMode != string(permissions.ModeManual) {
		t.Fatalf("idle mode did not apply immediately: %s", ag.services.cfg.PermissionMode)
	}
	if ag.services.perms.CurrentMode() != permissions.ModeManual {
		t.Fatalf("perms manager did not update: %s", ag.services.perms.CurrentMode())
	}
}
