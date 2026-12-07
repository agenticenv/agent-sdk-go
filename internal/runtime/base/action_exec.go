package base

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agenticenv/agent-sdk-go/internal/events"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
)

// ActionExecContext is what a tool execution step needs to recheck arguments a
// before-hook changed. It is plain data so durable runtimes can pass it to a step.
type ActionExecContext struct {
	RunID       string
	Run         ActionRunContext
	Session     actionpolicy.SessionState
	Call        ActionCall
	GatedDigest string
	Pending     []actionpolicy.PriorAction
}

// NewActionExecContext binds one gated call to the session the gate saw.
func NewActionExecContext(runID string, run ActionRunContext, session actionpolicy.SessionState, call ActionCall, verdict *ActionVerdict) ActionExecContext {
	in := ActionExecContext{RunID: runID, Run: run, Session: session, Call: call}
	if verdict != nil {
		in.GatedDigest = verdict.ArgsDigest
		in.Pending = verdict.Pending
	}
	return in
}

// ActionObservationFor returns the observation passed to [Runtime.ExecuteTool].
// Recheck is set only when hooks can change the arguments.
func (rt *Runtime) ActionObservationFor(in ActionExecContext) *ActionObservation {
	obs := &ActionObservation{GatedDigest: in.GatedDigest}
	if len(rt.AgentConfig.Hooks) == 0 {
		return obs
	}
	obs.Recheck = func(ctx context.Context, args map[string]any) (actionpolicy.Result, string, error) {
		return rt.RecheckAction(ctx, ActionGateInput{RunID: in.RunID, Run: in.Run}, in.Session, in.Pending, in.Call, args)
	}
	return obs
}

// ActionToolOutput is the result of one tool execution step under an action policy.
type ActionToolOutput struct {
	Content            string
	Status             string
	Cause              string
	ResultDigest       string
	DeliveredDigest    string
	ExecutedArgsDigest string
	ResultLabels       []string
	Recheck            actionpolicy.Result
	HookModified       bool
	HookArgsDigest     string
}

// NewActionToolOutput copies what obs saw during execution.
func NewActionToolOutput(content string, obs *ActionObservation) ActionToolOutput {
	out := ActionToolOutput{Content: content}
	if obs == nil {
		return out
	}
	out.Status = obs.Status
	out.Cause = obs.Cause
	out.ResultDigest = obs.ResultDigest
	out.DeliveredDigest = obs.DeliveredDigest
	out.ExecutedArgsDigest = obs.ExecutedArgsDigest
	out.ResultLabels = obs.ResultLabels
	out.Recheck = obs.RecheckResult
	out.HookModified = obs.HookModified
	out.HookArgsDigest = obs.HookArgsDigest
	return out
}

// Observation returns the step result as an observation for [FinishActionCompletion].
func (o ActionToolOutput) Observation() ActionObservation {
	return ActionObservation{
		Status: o.Status, Cause: o.Cause, ResultDigest: o.ResultDigest,
		DeliveredDigest: o.DeliveredDigest, ExecutedArgsDigest: o.ExecutedArgsDigest,
		ResultLabels: o.ResultLabels, RecheckResult: o.Recheck,
		HookModified: o.HookModified, HookArgsDigest: o.HookArgsDigest,
	}
}

// FinishActionCompletion fills the outcome for a call that passed the gate.
// A completion that already has a status is returned unchanged.
func FinishActionCompletion(done ActionCompletion, toolCallID, content string, failed bool, observed ActionObservation, args map[string]any) ActionCompletion {
	if done.Status != "" {
		return done
	}
	status := actionpolicy.OutcomeExecuted
	if failed {
		status = actionpolicy.OutcomeFailed
	}
	if observed.Status != "" {
		status = observed.Status
	}
	done.ToolCallID = toolCallID
	done.Status = status
	done.Cause = observed.Cause
	done.Recheck = observed.RecheckResult
	done.HookModified = observed.HookModified
	done.HookArgsDigest = observed.HookArgsDigest
	done.ResultLabels = observed.ResultLabels
	done.DeliveredDigest = observed.DeliveredDigest
	done.ExecutedArgsDigest = observed.ExecutedArgsDigest
	if observed.ResultDigest != "" {
		done.ResultDigest = observed.ResultDigest
	} else {
		done.ResultDigest = actionpolicy.DigestText(content)
	}
	if done.ExecutedArgsDigest == "" {
		if digest, err := actionpolicy.DigestJSON(args); err == nil {
			done.ExecutedArgsDigest = digest
		}
	}
	return done
}

// ChildActionContext is the context a delegated run inherits. The child keeps the
// parent's intent and requester, starts a fresh session, inherits the parent's
// labels, and adds one delegation hop.
func ChildActionContext(parent ActionRunContext, parentLabels []string, agentID, agentName, runID, toolCallID, query string) ActionRunContext {
	child := parent
	child.Task = query
	child.ConversationID = ""
	child.InheritedLabels = append([]string(nil), parentLabels...)
	child.Delegation = append(append([]actionpolicy.Hop(nil), parent.Delegation...), actionpolicy.Hop{
		AgentID: agentID, AgentName: agentName, RunID: runID, ActionID: toolCallID,
	})
	return child
}

// ChildActionCompletion binds the parent's outcome to the child's ledger.
// It returns an empty completion when the child signed nothing.
func ChildActionCompletion(toolCallID string, child *types.ActionSummary) ActionCompletion {
	if child == nil {
		return ActionCompletion{}
	}
	return ActionCompletion{
		ToolCallID:  toolCallID,
		ChildLabels: append([]string(nil), child.Labels...),
		Child:       &actionpolicy.ReceiptChild{ID: child.SessionID, Head: child.LedgerHead, Count: child.Count},
	}
}

// DeferTimeout is the configured deferral wait, or fallback when none is set.
func (rt *Runtime) DeferTimeout(fallback time.Duration) time.Duration {
	if timeout := rt.AgentConfig.ActionPolicy.Resolved().DeferTimeout; timeout > 0 {
		return timeout
	}
	return fallback
}

// DeferralCause maps an unapproved deferral resolution to its outcome cause.
func DeferralCause(res types.ActionResolution) (cause, note string) {
	switch res.Status {
	case types.ApprovalStatusRejected:
		return actionpolicy.CauseDeferralRejected, res.Note
	case types.ApprovalStatusTimedOut:
		return actionpolicy.CauseDeferralTimeout, ""
	case types.ApprovalStatusUnavailable:
		return actionpolicy.CauseApprovalUnavailable, ""
	default:
		return actionpolicy.CauseDeferralRejected, res.Note
	}
}

// NotExecutedCompletion is the outcome for a call that did not run.
func NotExecutedCompletion(toolCallID, content, cause string) ActionCompletion {
	return ActionCompletion{
		ToolCallID:   toolCallID,
		Status:       actionpolicy.OutcomeNotExecuted,
		Cause:        cause,
		ResultDigest: actionpolicy.DigestText(content),
	}
}

// FailedCompletion is the outcome for a call that failed, including a delegation that did not finish.
func FailedCompletion(toolCallID, content, errText string) ActionCompletion {
	return ActionCompletion{
		ToolCallID:   toolCallID,
		Status:       actionpolicy.OutcomeFailed,
		Error:        errText,
		ResultDigest: actionpolicy.DigestText(content),
	}
}

// ApprovalOf records who resolved a step-up or a deferral.
func ApprovalOf(kind string, status types.ApprovalStatus, method, resolver, note string) *actionpolicy.ReceiptApproval {
	return &actionpolicy.ReceiptApproval{
		Kind: kind, Status: string(status), Method: method, Resolver: resolver, Note: note,
	}
}

// ApprovalMethod is the receipt method for a step-up status that carries no explicit resolver method.
func ApprovalMethod(status types.ApprovalStatus) string {
	switch status {
	case types.ApprovalStatusTimedOut:
		return actionpolicy.MethodTimeout
	case types.ApprovalStatusUnavailable:
		return actionpolicy.MethodUnavailable
	default:
		return actionpolicy.MethodHuman
	}
}

// ApprovalCause is the outcome cause when a step-up pause did not approve the call.
func ApprovalCause(status types.ApprovalStatus) (string, bool) {
	switch status {
	case types.ApprovalStatusRejected:
		return actionpolicy.CauseApprovalRejected, true
	case types.ApprovalStatusTimedOut:
		return actionpolicy.CauseApprovalTimeout, true
	case types.ApprovalStatusUnavailable:
		return actionpolicy.CauseApprovalUnavailable, true
	default:
		return "", false
	}
}

// AttachDeferral records the deferral and the approval that closed it.
func AttachDeferral(done ActionCompletion, verdict *ActionVerdict, res types.ActionResolution) ActionCompletion {
	if verdict == nil {
		return done
	}
	done.Deferral = &actionpolicy.ReceiptDeferral{Reason: verdict.Reason, Method: res.Method}
	done.Approval = ApprovalOf(string(types.ApprovalRequestNameDeferral), res.Status, res.Method, res.Resolver, res.Note)
	return done
}

// StepUpClose is a step-up or tool-approval pause to bind into the outcome receipt.
type StepUpClose struct {
	Paused bool
	Kind   string
	Status types.ApprovalStatus
}

// AnnotateOutcome fills a missing execution outcome, then attaches deferral and step-up approval.
// A completion that already has a status is kept. A paused call that was not approved is not_executed.
// When both a deferral and a step-up pause exist, the step-up approval is the one recorded.
func AnnotateOutcome(
	done ActionCompletion,
	toolCallID, content string,
	failed bool,
	observed ActionObservation,
	args map[string]any,
	verdict *ActionVerdict,
	deferral *types.ActionResolution,
	stepUp StepUpClose,
) ActionCompletion {
	if verdict == nil {
		return done
	}
	if done.Status == "" {
		if cause, skip := ApprovalCause(stepUp.Status); stepUp.Paused && skip {
			done = NotExecutedCompletion(toolCallID, content, cause)
		} else {
			done = FinishActionCompletion(done, toolCallID, content, failed, observed, args)
		}
	}
	if deferral != nil && done.Deferral == nil {
		done = AttachDeferral(done, verdict, *deferral)
	}
	if stepUp.Paused {
		done.Approval = ApprovalOf(stepUp.Kind, stepUp.Status, ApprovalMethod(stepUp.Status), "", "")
	}
	return done
}

// DelegationFailure is a sub-agent call the parent records as failed and continues past.
type DelegationFailure struct {
	Message string
	Cause   string
}

func (e *DelegationFailure) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// FailedFromDelegation maps a [DelegationFailure] onto an outcome receipt.
// ok is false when err is a different error.
func FailedFromDelegation(toolCallID string, err error) (ActionCompletion, string, bool) {
	var failed *DelegationFailure
	if !errors.As(err, &failed) || failed == nil {
		return ActionCompletion{}, "", false
	}
	done := FailedCompletion(toolCallID, failed.Message, failed.Message)
	done.Cause = failed.Cause
	return done, failed.Message, true
}

// DeferralCompletion is the outcome for a deferred call that did not run.
func DeferralCompletion(verdict *ActionVerdict, content, cause string, res types.ActionResolution) ActionCompletion {
	return AttachDeferral(NotExecutedCompletion(verdict.ToolCallID, content, cause), verdict, res)
}

// ActionDeferredValue is the action_deferred payload for one call.
func ActionDeferredValue(agentName, toolCallID, toolName, displayName string, args map[string]any, token string, verdict *ActionVerdict) types.ActionDeferredRequestValue {
	return types.ActionDeferredRequestValue{
		AgentName: agentName, ToolCallID: toolCallID, ToolName: toolName,
		ToolDisplayName: displayName, Args: args, ApprovalToken: token,
		Reason: verdict.Reason, Rule: verdict.Rule,
	}
}

// ActionDeferredEvent is the CUSTOM event that announces a deferral.
func ActionDeferredEvent(value types.ActionDeferredRequestValue) events.AgentEvent {
	return events.NewAgentCustomEvent(string(events.AgentCustomEventNameActionDeferred), value)
}

// ParseActionDeferredEvent decodes the payload of an action_deferred event.
func ParseActionDeferredEvent(ev *events.AgentCustomEvent) (types.ActionDeferredRequestValue, error) {
	if ev == nil || events.AgentCustomEventName(ev.Name) != events.AgentCustomEventNameActionDeferred {
		return types.ActionDeferredRequestValue{}, fmt.Errorf("not an %s event", events.AgentCustomEventNameActionDeferred)
	}
	if v, ok := ev.Value.(types.ActionDeferredRequestValue); ok {
		return v, nil
	}
	raw, err := json.Marshal(ev.Value)
	if err != nil {
		return types.ActionDeferredRequestValue{}, err
	}
	var v types.ActionDeferredRequestValue
	if err := json.Unmarshal(raw, &v); err != nil {
		return types.ActionDeferredRequestValue{}, err
	}
	return v, nil
}
