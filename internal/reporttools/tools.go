// Package reporttools implements model-visible reports with host-bound identity.
package reporttools

import (
	"context"
	kit "github.com/mark3labs/kit/pkg/kit"
	"jawa/internal/reportprotocol"
)

type Binding struct {
	Identity func(context.Context) (reportprotocol.Identity, error)
	// FinalValue maps a committed report and its ACK to KIT's halting value.
	FinalValue func(reportprotocol.Request, reportprotocol.Ack) any
	// Prepare preserves original durable interaction identity on ambiguous retry.
	Prepare func(context.Context, reportprotocol.Request) (reportprotocol.Request, error)
	Submit  func(context.Context, reportprotocol.Request) (reportprotocol.Ack, error)
}
type SpecInput struct {
	Spec       string `json:"spec" description:"Implementation-ready specification based on repository inspection"`
	RepoCommit string `json:"repo_commit" description:"Full SHA of inspected repository commit"`
}
type ClarifyInput struct {
	Questions []string `json:"questions" description:"Nonempty clarification questions requiring operator answers"`
}
type CompleteInput struct {
	PRNumber int `json:"pr_number" description:"Positive pull request number opened for this task"`
}
type BlockerInput struct {
	Reason string `json:"reason" description:"Concrete reason this task cannot proceed"`
}

// Execute submits one typed report with host-bound identity. Engines that do
// not run Kit tools call it directly; the model never supplies identity.
func (b Binding) Execute(ctx context.Context, kind reportprotocol.Kind, p reportprotocol.Payload) (kit.ToolOutput, error) {
	if b.Identity == nil || b.Submit == nil {
		return kit.ErrorResult("typed report tools require a trusted managed NATS task; no identity may be supplied by the model"), nil
	}
	id, err := b.Identity(ctx)
	if err != nil {
		return kit.ErrorResult(err.Error()), nil
	}
	r, err := reportprotocol.NewRequest(id, kind, p)
	if err != nil {
		return kit.ErrorResult(err.Error()), nil
	}
	if b.Prepare != nil {
		r, err = b.Prepare(ctx, r)
		if err != nil {
			return kit.ErrorResult(err.Error()), nil
		}
	}
	ack, err := b.Submit(ctx, r)
	if err != nil {
		return kit.ErrorResult(err.Error()), nil
	}
	if !ack.Accepted || ack.Error != "" || ack.Version != reportprotocol.Version || ack.ReportID != r.ReportID {
		return kit.ErrorResult("typed report commit acknowledgement does not match report"), nil
	}
	var final any = r
	if b.FinalValue != nil {
		final = b.FinalValue(r, ack)
	}
	content := "Typed report committed."
	if kind == reportprotocol.ReportBlocker && ack.AwaitGuidance {
		content = "Typed report committed. This run is paused until the operator replies with guidance."
	}
	return kit.ToolOutput{Content: content, Halt: true, FinalValue: final, Metadata: ack}, nil
}
func ProposeSpec(b Binding) kit.Tool {
	return kit.NewTool("proposeSpec", "Submit an implementation-ready specification for operator review. Planning tasks only. Success pauses this run until review; rejected proposals may be revised in this same conversation.", func(ctx context.Context, in SpecInput) (kit.ToolOutput, error) {
		return b.Execute(ctx, reportprotocol.ProposeSpec, reportprotocol.Payload{Spec: in.Spec, RepoCommit: in.RepoCommit})
	})
}
func Clarify(b Binding) kit.Tool {
	return kit.NewTool("clarify", "Ask nonempty clarification questions for a planning task. Success durably pauses this run until operator answers; then continue this same conversation.", func(ctx context.Context, in ClarifyInput) (kit.ToolOutput, error) {
		return b.Execute(ctx, reportprotocol.Clarify, reportprotocol.Payload{Questions: in.Questions})
	})
}
func CompleteTask(b Binding) kit.Tool {
	return kit.NewTool("completeTask", "Report the opened PR for a build task. Build tasks only. Does not grant review readiness. Success means durable orchestrator commit and ends this run.", func(ctx context.Context, in CompleteInput) (kit.ToolOutput, error) {
		return b.Execute(ctx, reportprotocol.CompleteTask, reportprotocol.Payload{PRNumber: in.PRNumber})
	})
}
func ReportBlocker(b Binding) kit.Tool {
	return kit.NewTool("reportBlocker", "Report a concrete blocker for the current planning or build task that you cannot resolve yourself. Success means durable orchestrator commit and pauses this run until the operator replies with guidance; then continue this same conversation using that guidance.", func(ctx context.Context, in BlockerInput) (kit.ToolOutput, error) {
		return b.Execute(ctx, reportprotocol.ReportBlocker, reportprotocol.Payload{Reason: in.Reason})
	})
}
func Tools(b Binding) []kit.Tool {
	return []kit.Tool{Clarify(b), ProposeSpec(b), CompleteTask(b), ReportBlocker(b)}
}
