package temporal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agenticenv/agent-sdk-go/internal/events"
	agentrt "github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// AgentActionSessionInput loads the ledger for one run.
type AgentActionSessionInput struct {
	AgentFingerprint string                `json:"agentFingerprint,omitempty"`
	RunID            string                `json:"runId"`
	Run              base.ActionRunContext `json:"run"`
}

// AgentActionGateActivityInput is one gate step.
type AgentActionGateActivityInput struct {
	AgentFingerprint string               `json:"agentFingerprint,omitempty"`
	Gate             base.ActionGateInput `json:"gate"`
}

// AgentActionRecordActivityInput is one record step.
type AgentActionRecordActivityInput struct {
	AgentFingerprint string                 `json:"agentFingerprint,omitempty"`
	Record           base.ActionRecordInput `json:"record"`
}

func (rt *TemporalRuntime) AgentActionSessionActivity(ctx context.Context, in AgentActionSessionInput) (actionpolicy.SessionState, error) {
	if err := rt.verifyAgentFingerprint(ctx, in.AgentFingerprint, nil); err != nil {
		return actionpolicy.SessionState{}, err
	}
	state, err := rt.LoadActionSession(ctx, in.RunID, in.Run)
	if err != nil {
		return actionpolicy.SessionState{}, actionPolicyActivityError(err)
	}
	return state, nil
}

func (rt *TemporalRuntime) AgentActionGateActivity(ctx context.Context, in AgentActionGateActivityInput) (base.ActionGateOutput, error) {
	if err := rt.verifyAgentFingerprint(ctx, in.AgentFingerprint, nil); err != nil {
		return base.ActionGateOutput{}, err
	}
	out, err := rt.GateActions(ctx, in.Gate)
	if err != nil {
		return base.ActionGateOutput{}, actionPolicyActivityError(err)
	}
	return out, nil
}

func (rt *TemporalRuntime) AgentActionRecordActivity(ctx context.Context, in AgentActionRecordActivityInput) (base.ActionRecordOutput, error) {
	if err := rt.verifyAgentFingerprint(ctx, in.AgentFingerprint, nil); err != nil {
		return base.ActionRecordOutput{}, err
	}
	out, err := rt.RecordActions(ctx, in.Record)
	if err != nil {
		return base.ActionRecordOutput{}, actionPolicyActivityError(err)
	}
	return out, nil
}

func actionPolicyActivityError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, actionpolicy.ErrSessionConflict) || errors.Is(err, types.ErrActionPolicyUnavailable) {
		return temporal.NewNonRetryableApplicationError(err.Error(), "ActionPolicyUnavailable", err)
	}
	return err
}

// actionRun is the run context for the gate, record, and execution steps.
func actionRun(input AgentWorkflowInput) base.ActionRunContext {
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

func (rt *TemporalRuntime) prepareActionSession(ctx workflow.Context, input *AgentWorkflowInput, policies agentrt.ExecutionPolicies) error {
	if !rt.HasActionPolicy() || input.State == nil || input.State.ActionReady {
		return nil
	}
	run := actionRun(*input)
	actCtx := workflow.WithActivityOptions(ctx, execActivityOptions(policies.ActionPolicy, "AgentActionSessionActivity_"+input.RunID, false))
	var state actionpolicy.SessionState
	if err := workflow.ExecuteActivity(actCtx, rt.AgentActionSessionActivity, AgentActionSessionInput{
		AgentFingerprint: input.AgentFingerprint, RunID: input.RunID, Run: run,
	}).Get(actCtx, &state); err != nil {
		return err
	}
	input.State.ActionSession = state
	input.State.ActionLoadedHead = state.Head
	input.State.ActionReady = true
	return nil
}

// gateActionBatch signs decisions for calls. slot is appended to the activity ID and is
// empty for a whole-batch gate, or the call index when calls are gated one at a time.
func (rt *TemporalRuntime) gateActionBatch(
	ctx workflow.Context,
	input *AgentWorkflowInput,
	iteration int,
	calls []ToolCallRequest,
	policies agentrt.ExecutionPolicies,
	emit func(workflow.Context, events.AgentEvent) error,
	slot string,
) ([]base.ActionVerdict, error) {
	if !rt.HasActionPolicy() {
		return nil, nil
	}
	if err := rt.prepareActionSession(ctx, input, policies); err != nil {
		return nil, err
	}
	now := workflow.Now(ctx).UTC()
	gateCalls := make([]base.ActionCall, len(calls))
	for i, call := range calls {
		gateCalls[i] = base.ActionCall{
			ID: call.ToolCallID, Tool: call.ToolName, Kind: string(call.ToolKind),
			Args: call.Args, Unknown: call.Unknown, Iteration: iteration,
		}
	}
	actCtx := workflow.WithActivityOptions(ctx, execActivityOptions(policies.ActionPolicy, actionActivityID("AgentActionGateActivity", input.RunID, iteration, slot), false))
	var out base.ActionGateOutput
	err := workflow.ExecuteActivity(actCtx, rt.AgentActionGateActivity, AgentActionGateActivityInput{
		AgentFingerprint: input.AgentFingerprint,
		Gate: base.ActionGateInput{
			RunID: input.RunID, Now: now, Calls: gateCalls, Session: input.State.ActionSession,
			Run:              actionRun(*input),
			DeferralsThisRun: input.State.ActionDeferrals,
		},
	}).Get(actCtx, &out)
	if err != nil {
		return nil, err
	}
	input.State.ActionDeferrals = out.DeferralsThisRun
	for _, verdict := range out.Verdicts {
		if err := emit(ctx, base.DecisionEvent(verdict)); err != nil {
			return nil, err
		}
	}
	return out.Verdicts, nil
}

func (rt *TemporalRuntime) recordActionBatch(
	ctx workflow.Context,
	input *AgentWorkflowInput,
	iteration int,
	verdicts []base.ActionVerdict,
	results []agentToolResult,
	policies agentrt.ExecutionPolicies,
	slot string,
) error {
	if len(verdicts) == 0 {
		return nil
	}
	now := workflow.Now(ctx).UTC()
	completed := make([]base.ActionCompletion, len(verdicts))
	for i, verdict := range verdicts {
		if i < len(results) && results[i].completion.Status != "" {
			completed[i] = results[i].completion
			completed[i].ToolCallID = verdict.ToolCallID
			continue
		}
		status := actionpolicy.OutcomeExecuted
		cause := ""
		if verdict.Result == actionpolicy.ResultDeny {
			status = actionpolicy.OutcomeNotExecuted
			cause = verdict.Cause
		} else if i < len(results) && results[i].failed {
			status = actionpolicy.OutcomeFailed
		}
		content := ""
		if i < len(results) {
			content = results[i].message.Content
		}
		completed[i] = base.ActionCompletion{
			ToolCallID: verdict.ToolCallID, Status: status, Cause: cause,
			ResultDigest: actionpolicy.DigestText(content),
		}
	}
	actCtx := workflow.WithActivityOptions(ctx, execActivityOptions(policies.ActionPolicy, actionActivityID("AgentActionRecordActivity", input.RunID, iteration, slot), false))
	var out base.ActionRecordOutput
	err := workflow.ExecuteActivity(actCtx, rt.AgentActionRecordActivity, AgentActionRecordActivityInput{
		AgentFingerprint: input.AgentFingerprint,
		Record: base.ActionRecordInput{
			RunID: input.RunID, Now: now, Session: input.State.ActionSession,
			Run:      actionRun(*input),
			Verdicts: verdicts, Completed: completed, LoadedHead: input.State.ActionLoadedHead,
		},
	}).Get(actCtx, &out)
	if err != nil {
		return err
	}
	input.State.ActionSession = out.Session
	input.State.ActionLoadedHead = out.LoadedHead
	input.State.ActionDenied += out.Summary.Denied
	input.State.ActionDeferred += out.Summary.Deferred
	return nil
}

func actionActivityID(name, runID string, iteration int, slot string) string {
	id := fmt.Sprintf("%s_%s_%d", name, runID, iteration)
	if slot != "" {
		id += "_" + slot
	}
	return id
}

func actionRunSummary(input AgentWorkflowInput) *types.ActionSummary {
	if input.State == nil || !input.State.ActionReady {
		return nil
	}
	summary := base.SummaryFrom(input.State.ActionSession, input.RunID)
	summary.Denied = input.State.ActionDenied
	summary.Deferred = input.State.ActionDeferred
	return &summary
}

func actionVerdictAt(verdicts []base.ActionVerdict, idx int) *base.ActionVerdict {
	if idx < 0 || idx >= len(verdicts) {
		return nil
	}
	return &verdicts[idx]
}

// applyActionVerdict pauses a STEP_UP call for tool approval. DEFER waits on its own activity.
func applyActionVerdict(tc ToolCallRequest, verdict *base.ActionVerdict) ToolCallRequest {
	if verdict == nil {
		return tc
	}
	if verdict.Result == actionpolicy.ResultStepUp {
		tc.NeedsApproval = true
	}
	return tc
}

func (rt *TemporalRuntime) actionExecContext(input agentToolCallInput, tc ToolCallRequest) base.ActionExecContext {
	var session actionpolicy.SessionState
	if input.input.State != nil {
		session = input.input.State.ActionSession
	}
	return base.NewActionExecContext(input.input.RunID, actionRun(input.input), session, base.ActionCall{
		ID: tc.ToolCallID, Tool: tc.ToolName, Kind: string(tc.ToolKind), Args: tc.Args, Iteration: input.iteration,
	}, input.verdict)
}

// childActionContext is the policy context a delegated workflow inherits from this run.
func (rt *TemporalRuntime) childActionContext(input AgentWorkflowInput, tc ToolCallRequest, query string) base.ActionRunContext {
	var labels []string
	if input.State != nil {
		labels = input.State.ActionSession.Labels
	}
	agentID := ""
	if rt.AgentConfig.ActionPolicy != nil {
		agentID = rt.AgentConfig.ActionPolicy.AgentID
	}
	return base.ChildActionContext(actionRun(input), labels, agentID, rt.AgentSpec.Name, input.RunID, tc.ToolCallID, query)
}

// AgentActionToolExecuteInput is one tool execution under an action policy.
type AgentActionToolExecuteInput struct {
	Tool   AgentToolExecuteInput  `json:"tool"`
	Action base.ActionExecContext `json:"action"`
}

// AgentActionToolExecuteActivity runs one gated tool call. Arguments a before-hook
// changes are rechecked, and the result digests and labels are returned for the outcome receipt.
func (rt *TemporalRuntime) AgentActionToolExecuteActivity(ctx context.Context, in AgentActionToolExecuteInput) (base.ActionToolOutput, error) {
	tools, err := rt.fetchTools(ctx)
	if err != nil {
		return base.ActionToolOutput{}, err
	}
	if err := rt.verifyAgentFingerprint(ctx, in.Tool.AgentFingerprint, tools); err != nil {
		return base.ActionToolOutput{}, err
	}
	stopHB := startLongActivityHeartbeats(ctx)
	defer stopHB()
	obs := rt.ActionObservationFor(in.Action)
	text, err := rt.ExecuteTool(ctx, base.ExecuteToolInput{
		Logger:     newActivityLogger(activity.GetLogger(ctx)),
		Tools:      tools,
		ToolName:   in.Tool.ToolName,
		Args:       in.Tool.Args,
		ToolCallID: in.Tool.ToolCallID,
		RunID:      in.Tool.RunID,
		Iteration:  in.Tool.Iteration,
		Action:     obs,
	}, in.Tool.MemoryScope)
	if err != nil {
		return base.ActionToolOutput{}, err
	}
	return base.NewActionToolOutput(text, obs), nil
}

// AgentActionDeferralInput is one deferred call waiting for a resolver.
type AgentActionDeferralInput struct {
	AgentFingerprint string                           `json:"agentFingerprint,omitempty"`
	StreamWorkflowID string                           `json:"streamWorkflowId,omitempty"`
	Value            types.ActionDeferredRequestValue `json:"value"`
}

// AgentActionDeferralActivity publishes action_deferred with an ar1: token and waits
// until the driver completes it with a [types.ActionResolution].
func (rt *TemporalRuntime) AgentActionDeferralActivity(ctx context.Context, in AgentActionDeferralInput) (types.ActionResolution, error) {
	if err := rt.verifyAgentFingerprint(ctx, in.AgentFingerprint, nil); err != nil {
		return types.ActionResolution{}, err
	}
	logger := activity.GetLogger(ctx)
	value := in.Value
	value.ApprovalToken = base.PrefixActionToken(base64.StdEncoding.EncodeToString(activity.GetInfo(ctx).TaskToken))
	eventBytes, err := base.ActionDeferredEvent(value).ToJSON()
	if err != nil {
		return types.ActionResolution{}, fmt.Errorf("activity: marshal action deferral event: %w", err)
	}
	sc := rt.newActivityStreamClient(ctx, in.StreamWorkflowID)
	if sc == nil {
		return deferralUnavailable(), nil
	}
	sc.Topic(streamTopicEvents).Publish(json.RawMessage(eventBytes), true)
	if closeErr := sc.Close(ctx); closeErr != nil {
		logger.Warn("activity: action deferral event flush failed, returning unavailable",
			"scope", "activity", "tool", value.ToolName, "error", closeErr)
		return deferralUnavailable(), nil
	}
	return types.ActionResolution{}, activity.ErrResultPending
}

func deferralUnavailable() types.ActionResolution {
	return types.ActionResolution{Status: types.ApprovalStatusUnavailable, Method: actionpolicy.MethodUnavailable}
}

// waitActionDeferral pauses one deferred call until a resolver answers or DeferTimeout passes.
// The deferral is unavailable when the run does not publish CUSTOM events.
func (rt *TemporalRuntime) waitActionDeferral(input agentToolCallInput, tc ToolCallRequest) (types.ActionResolution, error) {
	if !customEventsEnabled(input.input.EventTypes) {
		return deferralUnavailable(), nil
	}
	actCtx := workflow.WithActivityOptions(input.wfCtx, workflow.ActivityOptions{
		ActivityID:          input.deferralActivityID,
		StartToCloseTimeout: rt.DeferTimeout(input.approvalTimeout),
		RetryPolicy:         retryPolicy(1),
	})
	if input.pendingApprovals != nil {
		input.pendingApprovals[tc.ToolCallID] = &pendingApproval{ActivityID: input.deferralActivityID}
	}
	var res types.ActionResolution
	err := workflow.ExecuteActivity(actCtx, rt.AgentActionDeferralActivity, AgentActionDeferralInput{
		AgentFingerprint: input.input.AgentFingerprint,
		StreamWorkflowID: input.streamWorkflowID,
		Value:            base.ActionDeferredValue(rt.AgentSpec.Name, tc.ToolCallID, tc.ToolName, tc.ToolDisplayName, tc.Args, "", input.verdict),
	}).Get(actCtx, &res)
	if input.pendingApprovals != nil && !temporal.IsCanceledError(err) {
		delete(input.pendingApprovals, tc.ToolCallID)
	}
	if err != nil {
		if temporal.IsTimeoutError(err) {
			return types.ActionResolution{Status: types.ApprovalStatusTimedOut, Method: actionpolicy.MethodTimeout}, nil
		}
		return types.ActionResolution{}, err
	}
	return res, nil
}

func customEventsEnabled(eventTypes []events.AgentEventType) bool {
	for _, et := range eventTypes {
		if et == events.AgentEventAll || et == events.AgentEventTypeCustom {
			return true
		}
	}
	return false
}
