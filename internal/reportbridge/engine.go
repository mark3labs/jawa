package reportbridge

import (
	"context"
	"sync"

	kit "github.com/mark3labs/kit/pkg/kit"
	"jawa/internal/reportprotocol"
	"jawa/internal/reporttools"
)

// hostToolCall carries a tool call ID minted by a host-owned engine. Kit's
// context key is private, and an engine that does not run Kit tools still
// needs one trusted ID per report interaction.
type hostToolCall struct{}

func toolCallID(ctx context.Context) string {
	if id, _ := ctx.Value(hostToolCall{}).(string); id != "" {
		return id
	}
	return kit.ToolCallIDFromContext(ctx)
}

// acquireTurn takes one slot of the live concurrency gate. The slot is
// released when ctx ends or the returned function is called, whichever is
// first. Without a gate both are no-ops.
func (b *Bridge) acquireTurn(ctx context.Context) (func(), error) {
	if b.gate == nil {
		return func() {}, nil
	}
	if err := b.gate.Acquire(ctx); err != nil {
		return nil, err
	}
	var once sync.Once
	release := func() { once.Do(b.gate.Release) }
	stop := context.AfterFunc(ctx, release)
	return func() { stop(); release() }, nil
}

// BeginTurn is Setup for an engine that is not Kit. It takes a concurrency
// slot for the life of ctx, replays an unconfirmed report intent, and reports
// whether the turn is a conversational follow-up without workflow authority.
func (b *Bridge) BeginTurn(ctx context.Context, runID string) (followup bool, err error) {
	release, err := b.acquireTurn(ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	b.mu.RLock()
	runner := b.runner
	b.mu.RUnlock()
	if runner != nil {
		records, err := runner.Journal().Replay(ctx, runID)
		if err != nil {
			return false, err
		}
		followup = chatFollowup(records)
	}
	if err = b.recoverIntent(ctx, runID); err != nil {
		return false, err
	}
	return followup, nil
}

// Report submits one typed report for an engine-owned tool call. callID is
// minted by the host for this interaction; task, agent, run, attempt and turn
// come from the journal and the runtime exactly as they do for Kit tools.
// A Halt output means the report is committed and the turn must end;
// FinalValue is then the runtime suspension or the terminal request.
func (b *Bridge) Report(ctx context.Context, runID, callID string, kind reportprotocol.Kind, p reportprotocol.Payload) (kit.ToolOutput, error) {
	ctx = context.WithValue(ctx, hostToolCall{}, callID)
	return reporttools.Binding{
		Identity:   func(ctx context.Context) (reportprotocol.Identity, error) { return b.identity(ctx, runID) },
		Submit:     b.submit,
		FinalValue: suspensionValue,
		Prepare:    b.prepareRetry,
	}.Execute(ctx, kind, p)
}
