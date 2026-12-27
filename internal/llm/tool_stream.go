package llm

import "context"

type toolObserverKey struct{}

// WithToolObserver starts a fresh observer for each wire attempt. Completed
// blocks are provisional until the caller receives a successful StreamResult.
func WithToolObserver(ctx context.Context, start func() func(ToolCall)) context.Context {
	return context.WithValue(ctx, toolObserverKey{}, start)
}

// Only publish a contiguous prefix. A missing block could be a write that
// must run before a subsequent read. Non-tool blocks count toward the index.
func observeBlocks(ctx context.Context) func(int, *ToolCall) {
	var emit func(ToolCall)
	if start, ok := ctx.Value(toolObserverKey{}).(func() func(ToolCall)); ok {
		emit = start()
	}
	next := 0
	return func(index int, call *ToolCall) {
		if index != next {
			emit = nil
		}
		next++
		if emit != nil && call != nil {
			emit(*call)
		}
	}
}
