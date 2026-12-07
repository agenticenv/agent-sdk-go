package restate

import (
	"fmt"
	"time"

	"github.com/agenticenv/agent-sdk-go/internal/events"
	sdkruntime "github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	restatesdk "github.com/restatedev/sdk-go"
)

type restateActionLedger struct {
	session    actionpolicy.SessionState
	deferrals  int
	loadedHead string
	summary    types.ActionSummary
	ready      bool
}

// executeToolsWithActionPolicy gates, executes, and records calls under the action policy.
// Sequential mode does all three per call so each decision sees the earlier outcomes.
// Parallel mode gates the batch, runs it concurrently, then records the batch.
func (rt *RestateRuntime) executeToolsWithActionPolicy(
	ctx restatesdk.Context,
	input *AgentLoopInput,
	messageID string,
	iteration int,
	calls []base.ToolCallRequest,
	policies sdkruntime.ExecutionPolicies,
	emit func(events.AgentEvent),
	mode types.AgentToolExecutionMode,
) ([]toolResult, error) {
	if err := rt.ensureRestateActionSession(ctx, input, policies); err != nil {
		return nil, err
	}
	if mode == types.AgentToolExecutionModeSequential {
		results := make([]toolResult, len(calls))
		for i, call := range calls {
			slot := fmt.Sprintf("%d-%d", iteration, i)
			now, verdicts, err := rt.gateRestateActions(ctx, input, iteration, calls[i:i+1], policies, emit, slot)
			if err != nil {
				return nil, err
			}
			call = restateApplyVerdict(call, verdicts[0])
			results[i] = rt.executeSingleToolOrFail(ctx, *input, messageID, iteration, call, policies, emit, &verdicts[0])
			if err := rt.recordRestateActions(ctx, input, now, verdicts, results[i:i+1], policies, slot); err != nil {
				return nil, err
			}
		}
		return results, nil
	}
	slot := fmt.Sprintf("%d", iteration)
	now, verdicts, err := rt.gateRestateActions(ctx, input, iteration, calls, policies, emit, slot)
	if err != nil {
		return nil, err
	}
	results, err := rt.executeToolsParallel(ctx, *input, messageID, iteration, calls, policies, emit, verdicts)
	if err != nil {
		return nil, err
	}
	if err := rt.recordRestateActions(ctx, input, now, verdicts, results, policies, slot); err != nil {
		return nil, err
	}
	return results, nil
}

// gateRestateActions signs one decision per call. slot keeps the journal step names unique.
func (rt *RestateRuntime) gateRestateActions(
	ctx restatesdk.Context,
	input *AgentLoopInput,
	iteration int,
	calls []base.ToolCallRequest,
	policies sdkruntime.ExecutionPolicies,
	emit func(events.AgentEvent),
	slot string,
) (time.Time, []base.ActionVerdict, error) {
	now, err := executeWithPolicy(ctx, "action-now-"+slot, policies.ActionPolicy, func(restatesdk.RunContext) (time.Time, error) {
		return time.Now().UTC(), nil
	})
	if err != nil {
		return time.Time{}, nil, err
	}
	gateCalls := make([]base.ActionCall, len(calls))
	for i, call := range calls {
		gateCalls[i] = base.ActionCall{
			ID: call.ToolCallID, Tool: call.ToolName, Kind: string(call.ToolKind),
			Args: call.Args, Unknown: call.Unknown, Iteration: iteration,
		}
	}
	out, err := executeWithPolicy(ctx, "action-gate-"+slot, policies.ActionPolicy, func(runCtx restatesdk.RunContext) (base.ActionGateOutput, error) {
		return rt.GateActions(runCtx, base.ActionGateInput{
			RunID: input.RunID, Now: now, Calls: gateCalls, Session: input.actionLedger.session,
			Run:              restateActionRun(*input),
			DeferralsThisRun: input.actionLedger.deferrals,
		})
	})
	if err != nil {
		return time.Time{}, nil, err
	}
	input.actionLedger.deferrals = out.DeferralsThisRun
	for _, verdict := range out.Verdicts {
		emit(base.DecisionEvent(verdict))
	}
	return now, out.Verdicts, nil
}

// recordRestateActions signs one outcome per verdict and advances the session.
func (rt *RestateRuntime) recordRestateActions(
	ctx restatesdk.Context,
	input *AgentLoopInput,
	now time.Time,
	verdicts []base.ActionVerdict,
	results []toolResult,
	policies sdkruntime.ExecutionPolicies,
	slot string,
) error {
	recorded, err := executeWithPolicy(ctx, "action-record-"+slot, policies.ActionPolicy, func(runCtx restatesdk.RunContext) (base.ActionRecordOutput, error) {
		completed := make([]base.ActionCompletion, len(verdicts))
		for i, verdict := range verdicts {
			if results[i].completion.Status != "" {
				completed[i] = results[i].completion
				completed[i].ToolCallID = verdict.ToolCallID
				continue
			}
			status := actionpolicy.OutcomeExecuted
			cause := ""
			if verdict.Result == actionpolicy.ResultDeny {
				status = actionpolicy.OutcomeNotExecuted
				cause = verdict.Cause
			} else if results[i].failed {
				status = actionpolicy.OutcomeFailed
			}
			completed[i] = base.ActionCompletion{
				ToolCallID: verdict.ToolCallID, Status: status, Cause: cause,
				ResultDigest: actionpolicy.DigestText(results[i].message.Content),
			}
		}
		return rt.RecordActions(runCtx, base.ActionRecordInput{
			RunID: input.RunID, Now: now, Session: input.actionLedger.session,
			Run:      restateActionRun(*input),
			Verdicts: verdicts, Completed: completed, LoadedHead: input.actionLedger.loadedHead,
		})
	})
	if err != nil {
		return err
	}
	input.actionLedger.session = recorded.Session
	input.actionLedger.loadedHead = recorded.LoadedHead
	input.actionLedger.summary.SessionID = recorded.Summary.SessionID
	input.actionLedger.summary.LedgerHead = recorded.Summary.LedgerHead
	input.actionLedger.summary.Count = recorded.Summary.Count
	input.actionLedger.summary.Labels = recorded.Summary.Labels
	input.actionLedger.summary.Denied += recorded.Summary.Denied
	input.actionLedger.summary.Deferred += recorded.Summary.Deferred
	return nil
}

func (rt *RestateRuntime) ensureRestateActionSession(ctx restatesdk.Context, input *AgentLoopInput, policies sdkruntime.ExecutionPolicies) error {
	if input.actionLedger != nil && input.actionLedger.ready {
		return nil
	}
	state, err := executeWithPolicy(ctx, "action-session", policies.ActionPolicy, func(runCtx restatesdk.RunContext) (actionpolicy.SessionState, error) {
		return rt.LoadActionSession(runCtx, input.RunID, restateActionRun(*input))
	})
	if err != nil {
		return err
	}
	input.actionLedger = &restateActionLedger{session: state, loadedHead: state.Head, ready: true}
	return nil
}

func restateActionSummary(input AgentLoopInput) *types.ActionSummary {
	if input.actionLedger == nil || !input.actionLedger.ready {
		return nil
	}
	summary := input.actionLedger.summary
	return &summary
}

// restateApplyVerdict pauses a STEP_UP call for tool approval. DEFER waits on its own awakeable.
func restateApplyVerdict(tc base.ToolCallRequest, verdict base.ActionVerdict) base.ToolCallRequest {
	if verdict.Result == actionpolicy.ResultStepUp {
		tc.NeedsApproval = true
	}
	return tc
}

// restateActionRun is the run context for the gate, record, and execution steps.
func restateActionRun(input AgentLoopInput) base.ActionRunContext {
	run := input.Action
	if run.Intent == "" {
		run.Intent = input.UserPrompt
	}
	if run.Task == "" {
		run.Task = input.UserPrompt
	}
	run.ConversationID = input.ConversationID
	return run
}

func (rt *RestateRuntime) actionExecContext(input AgentLoopInput, tc base.ToolCallRequest, iteration int, verdict *base.ActionVerdict) base.ActionExecContext {
	var session actionpolicy.SessionState
	if input.actionLedger != nil {
		session = input.actionLedger.session
	}
	return base.NewActionExecContext(input.RunID, restateActionRun(input), session, base.ActionCall{
		ID: tc.ToolCallID, Tool: tc.ToolName, Kind: string(tc.ToolKind), Args: tc.Args, Iteration: iteration,
	}, verdict)
}

// childActionContext is the policy context a delegated AgentLoop inherits from this run.
func (rt *RestateRuntime) childActionContext(input AgentLoopInput, tc base.ToolCallRequest, query string) base.ActionRunContext {
	var labels []string
	if input.actionLedger != nil {
		labels = input.actionLedger.session.Labels
	}
	agentID := ""
	if rt.AgentConfig.ActionPolicy != nil {
		agentID = rt.AgentConfig.ActionPolicy.AgentID
	}
	return base.ChildActionContext(restateActionRun(input), labels, agentID, rt.AgentSpec.Name, input.RunID, tc.ToolCallID, query)
}

// waitActionDeferral emits action_deferred with an ar1: awakeable token and waits for a
// [types.ActionResolution] or DeferTimeout. It is unavailable when no one can resolve it.
func (rt *RestateRuntime) waitActionDeferral(
	ctx restatesdk.Context,
	input AgentLoopInput,
	tc base.ToolCallRequest,
	verdict *base.ActionVerdict,
	emit func(events.AgentEvent),
) (types.ActionResolution, error) {
	if !input.IsStreamHandler && rt.approvalHandler == nil {
		return types.ActionResolution{Status: types.ApprovalStatusUnavailable, Method: actionpolicy.MethodUnavailable}, nil
	}
	awake := restatesdk.Awakeable[types.ActionResolution](ctx)
	token := base.PrefixActionToken(awake.Id())
	emit(base.ActionDeferredEvent(base.ActionDeferredValue(rt.AgentSpec.Name, tc.ToolCallID, tc.ToolName, tc.ToolDisplayName, tc.Args, token, verdict)))
	timeout := restatesdk.After(ctx, rt.DeferTimeout(rt.approvalTaskTimeout()))
	first, err := restatesdk.WaitFirst(ctx, awake, timeout)
	if err != nil {
		return types.ActionResolution{}, err
	}
	if first == timeout {
		if err := timeout.Done(); err != nil {
			return types.ActionResolution{}, err
		}
		return types.ActionResolution{Status: types.ApprovalStatusTimedOut, Method: actionpolicy.MethodTimeout}, nil
	}
	return awake.Result()
}
