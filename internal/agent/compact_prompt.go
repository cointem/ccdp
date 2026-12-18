package agent

import (
	"context"
	"fmt"
	"strings"

	"ccdp/internal/compaction"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
)

const (
	summaryPrefix = compaction.SummaryPrefix
	compactSystem = compaction.SystemPrompt
)

func compactCut(history []messages.Message, keep, budget int) int {
	return compaction.Cut(history, keep, budget)
}

func estimateHistoryTokens(history []messages.Message) int {
	return compaction.EstimateHistoryTokens(history)
}

func collectOutputReferences(history []messages.Message) []messages.OutputReference {
	return compaction.CollectOutputReferences(history)
}

func renderSpanView(span []messages.Message, inputLimit int) string {
	return compaction.RenderSpanView(span, inputLimit)
}

func (a *Agent) pruneToolOutputs(ctx context.Context, history []messages.Message, keep int) ([]messages.Message, bool) {
	return compaction.PruneToolOutputs(ctx, history, keep, a.historyArtifacts)
}

func (a *Agent) restoreContextSnippet(keptTail []messages.Message) string {
	var disc []string
	a.mu.Lock()
	for n := range a.discovery.discovered {
		if a.discovery.deferTools[n] || protocol.IsMCPToolName(n) {
			disc = append(disc, n)
		}
	}
	a.mu.Unlock()
	return compaction.BuildRestoreSnippet(disc, a.todoSection(), keptTail)
}

// traceEscapeHatch appends the full-session trace file path to a compaction
// summary so deep historical details remain recoverable via the Read tool.
func (a *Agent) traceEscapeHatch() string {
	path := a.TracePath()
	if path == "" {
		return ""
	}
	return "\n\n(Verbatim record of the full pre-compaction conversation: " + path +
		" — JSONL events; use the Read tool on it if you need exact historical details.)"
}

// summarize asks the model to compress a span of messages into a structured
// summary. It runs synchronously on the given context and uses the active
// client/model so a fallback switch is respected.
func (a *Agent) summarize(ctx context.Context, span []messages.Message) (string, error) {
	return a.summarizeWithLimit(ctx, span, 0)
}

func (a *Agent) summarizeWithLimit(ctx context.Context, span []messages.Message, maxOutput int) (string, error) {
	inputLimit := 6000 // per-message excerpt limit, also bounded in total below
	a.mu.Lock()
	binding := a.modelsState.activeBinding
	if binding.model == "" {
		binding.model = a.modelsState.activeModel
	}
	metadata := requestJournalMetadata{
		Config:           cloneConfig(a.services.cfg),
		SettingsRevision: a.sequences.settingsRev,
		ContextRevision:  a.sequences.contextRev,
		CatalogVersion:   a.sequences.catalogVersion,
		Turn:             a.sequences.turnSeq,
		Step:             a.sequences.stepSeq,
		HistoryLen:       len(a.historyLocked()),
	}
	window := a.contextWindowLocked()
	a.mu.Unlock()
	if binding.client == nil {
		return "", fmt.Errorf("summary provider is unavailable")
	}
	outputLimit := min(4096, max(1, window/4))
	if maxOutput > 0 {
		outputLimit = min(outputLimit, maxOutput)
	}
	if n := metadata.Config.MaxOutputTokensFor(binding.model); n > 0 {
		outputLimit = min(outputLimit, n)
	}
	if caps, ok := llm.ProviderCapabilitiesOf(binding.client); ok && caps.MaxOutputTokens > 0 {
		outputLimit = min(outputLimit, caps.MaxOutputTokens)
	}
	prefix := "Summarize the following conversation with the required section structure.\n\n--- conversation ---\n"
	inputBudget := window - outputLimit - llm.EstimateTokens(compactSystem+prefix) - 256
	if inputBudget <= 0 {
		return "", fmt.Errorf("summary context budget is too small")
	}
	view := compaction.RenderSpanView(span, inputLimit)
	view = compaction.TruncateToTokens(view, inputBudget)
	req := llm.CompletionRequest{
		ReasoningEffort: metadata.Config.ReasoningEffort,
		Verbosity:       metadata.Config.Verbosity,
		Model:           binding.model,
		Messages: []llm.ChatMessage{
			{Role: "system", Content: compactSystem},
			{Role: "user", Content: prefix + view},
		},
		Stream:    true,
		MaxTokens: intPtr(outputLimit),
	}
	applyGenerationRequest(metadata.Config, &req)
	call, err := a.prepareProviderCall(binding, req)
	if err != nil {
		return "", err
	}
	res, err := a.streamPrepared(ctx, "compact", call, metadata, nil, nil)
	if err != nil {
		return "", err
	}
	if res.FinishReason != "stop" || len(res.ToolCalls) != 0 {
		return "", fmt.Errorf("summary did not complete normally (finish reason %q, tool calls %d)", res.FinishReason, len(res.ToolCalls))
	}
	out := strings.TrimSpace(res.Text)
	if out == "" {
		return "", fmt.Errorf("empty summary")
	}
	return out, nil
}

func intPtr(n int) *int { return &n }
