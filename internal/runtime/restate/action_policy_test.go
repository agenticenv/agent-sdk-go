package restate

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"reflect"
	"regexp"
	"testing"
	"time"

	restatesdk "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/x/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/internal/events"
	sdkruntime "github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

type secretPayTool struct {
	cbSkipTool
	calls int
}

func (*secretPayTool) Name() string { return "pay" }
func (t *secretPayTool) Execute(context.Context, map[string]any) (any, error) {
	t.calls++
	return "the secret", nil
}

func policyRestateRuntime() *RestateRuntime {
	rt := testRestateRuntime("policy-agent")
	rt.AgentConfig.ActionPolicy = &actionpolicy.Config{
		AgentID:      "agent-1",
		DeferTimeout: time.Minute,
		Classifier: actionpolicy.NewClassifier("c", actionpolicy.ClassifierConfig{
			Unclassified: []string{},
			Patterns:     map[string]*regexp.Regexp{"secret": regexp.MustCompile(`secret`)},
		}),
	}
	return rt
}

// expectDeferralAwakeable resolves the deferral with res, or fires the timer when res is nil.
func expectDeferralAwakeable(t *testing.T, ctx *mocks.MockContext, res *types.ActionResolution) {
	t.Helper()
	awake := mocks.NewMockAwakeableFuture(t)
	awake.EXPECT().Id().Return("awk-1")
	ctx.EXPECT().Awakeable().Return(awake).Once()
	after := ctx.EXPECT().MockAfter(time.Minute)
	wait := ctx.EXPECT().MockWaitIter(mock.Anything, mock.Anything)
	wait.Next().Return(true).Once()
	wait.Err().Return(nil).Once()
	if res == nil {
		wait.Value().Return(after).Once()
		after.EXPECT().Done().Return(nil).Once()
		return
	}
	wait.Value().Return(awake).Once()
	awake.EXPECT().ResultAndReturn(*res, nil).Once()
}

func TestExecuteSingleTool_ActionDeferral(t *testing.T) {
	cases := []struct {
		name       string
		stream     bool
		resolution *types.ActionResolution
		executed   bool
		cause      string
		method     string
	}{
		{name: "human approval runs without tool approval", stream: true,
			resolution: &types.ActionResolution{Status: types.ApprovalStatusApproved, Method: actionpolicy.MethodHuman}, executed: true},
		{name: "rejected", stream: true,
			resolution: &types.ActionResolution{Status: types.ApprovalStatusRejected, Method: actionpolicy.MethodHuman},
			cause:      actionpolicy.CauseDeferralRejected, method: actionpolicy.MethodHuman},
		{name: "timed out", stream: true,
			cause: actionpolicy.CauseDeferralTimeout, method: actionpolicy.MethodTimeout},
		{name: "no resolver is unavailable",
			cause: actionpolicy.CauseApprovalUnavailable, method: actionpolicy.MethodUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := policyRestateRuntime()
			tool := &secretPayTool{}
			ctx := mocks.NewMockContext(t)
			expectRunExecutes(ctx, 1).Maybe()
			if tc.stream {
				expectDeferralAwakeable(t, ctx, tc.resolution)
			}
			var emitted []events.AgentEvent
			verdict := &base.ActionVerdict{ToolCallID: "c1", Tool: "pay", Result: actionpolicy.ResultDefer, Reason: "needs review"}
			res, err := rt.executeSingleTool(restatesdk.WithMockContext(ctx), AgentLoopInput{
				agentLoopCore:   agentLoopCore{RunID: "r"},
				IsStreamHandler: tc.stream,
				Tools:           []interfaces.Tool{tool},
			}, "mid", 0,
				base.ToolCallRequest{ToolCallID: "c1", ToolName: "pay", ToolKind: types.ToolKindNative, NeedsApproval: true},
				sdkruntime.ExecutionPolicies{}, func(ev events.AgentEvent) { emitted = append(emitted, ev) }, verdict)
			require.NoError(t, err)

			var deferred []types.ActionDeferredRequestValue
			for _, ev := range emitted {
				if custom, ok := ev.(*events.AgentCustomEvent); ok && custom.Name == string(events.AgentCustomEventNameActionDeferred) {
					v, parseErr := base.ParseActionDeferredEvent(custom)
					require.NoError(t, parseErr)
					deferred = append(deferred, v)
				}
				if custom, ok := ev.(*events.AgentCustomEvent); ok {
					require.NotEqual(t, string(events.AgentCustomEventNameToolApproval), custom.Name)
				}
			}
			if tc.stream {
				require.Len(t, deferred, 1)
				require.Equal(t, "ar1:awk-1", deferred[0].ApprovalToken)
				require.Equal(t, "needs review", deferred[0].Reason)
			} else {
				require.Empty(t, deferred)
			}

			if tc.executed {
				require.Equal(t, 1, tool.calls)
				require.Equal(t, actionpolicy.OutcomeExecuted, res.completion.Status)
				require.Equal(t, []string{"secret"}, res.completion.ResultLabels)
				require.Equal(t, actionpolicy.DigestText("the secret"), res.completion.ResultDigest)
				require.NotNil(t, res.completion.Deferral)
				require.Equal(t, actionpolicy.MethodHuman, res.completion.Deferral.Method)
				require.NotNil(t, res.completion.Approval)
				require.Equal(t, string(types.ApprovalStatusApproved), res.completion.Approval.Status)
				require.Equal(t, actionpolicy.MethodHuman, res.completion.Approval.Method)
				return
			}
			require.Zero(t, tool.calls)
			require.Equal(t, actionpolicy.OutcomeNotExecuted, res.completion.Status)
			require.Equal(t, tc.cause, res.completion.Cause)
			require.NotNil(t, res.completion.Deferral)
			require.Equal(t, tc.method, res.completion.Deferral.Method)
			require.NotNil(t, res.completion.Approval)
			require.Equal(t, tc.method, res.completion.Approval.Method)
		})
	}
}

func TestDelegateToSubAgent_PropagatesActionContext(t *testing.T) {
	rt := policyRestateRuntime()
	rt.AgentConfig.Limits.Timeout = time.Minute
	ctx := mocks.NewMockContext(t)
	expectRunExecutes(ctx, 2).Once()
	client := mocks.NewMockClient(t)
	ctx.EXPECT().Service("AgentLoop_Child", agentLoopRunHandler).Return(client)
	fut := mocks.NewMockResponseFuture(t)
	var childReq AgentLoopRequest
	client.EXPECT().RequestFuture(mock.Anything, mock.Anything).Run(func(input any, _ ...restatesdk.RequestOption) {
		childReq = input.(AgentLoopRequest)
	}).Return(fut).Once()
	ctx.EXPECT().MockAfter(time.Minute)
	wait := ctx.EXPECT().MockWaitIter(mock.Anything, mock.Anything)
	wait.Next().Return(true).Once()
	wait.Value().Return(fut).Once()
	wait.Err().Return(nil).Once()
	child := &types.ActionSummary{SessionID: "child-run", LedgerHead: "child-head", Count: 2, Labels: []string{"secret"}}
	fut.EXPECT().ResponseAndReturn(&AgentLoopResponse{Result: &types.AgentRunResult{Content: "child done", Actions: child}}, nil).Once()

	content, _, actions, err := rt.delegateToSubAgent(restatesdk.WithMockContext(ctx), AgentLoopInput{
		agentLoopCore: agentLoopCore{
			RunID: "run-p", UserPrompt: "root task", MaxSubAgentDepth: 2,
			Action: base.ActionRunContext{Requester: actionpolicy.Requester{Principal: "alice"}},
		},
		actionLedger: &restateActionLedger{session: actionpolicy.SessionState{Labels: []string{"pii"}}, ready: true},
	}, base.ToolCallRequest{ToolCallID: "tc1", ToolName: "child", Args: map[string]any{"query": "find it"}},
		SubAgentRoute{Name: "Child", ServiceName: "AgentLoop_Child"}, func(events.AgentEvent) {})
	require.NoError(t, err)
	require.Equal(t, "child done", content)
	require.Equal(t, child, actions)

	require.Equal(t, "alice", childReq.Action.Requester.Principal)
	require.Equal(t, "root task", childReq.Action.Intent)
	require.Equal(t, "find it", childReq.Action.Task)
	require.Equal(t, []string{"pii"}, childReq.Action.InheritedLabels)
	require.Equal(t, []actionpolicy.Hop{{AgentID: "agent-1", AgentName: "policy-agent", RunID: "run-p", ActionID: "tc1"}}, childReq.Action.Delegation)

	done := base.ChildActionCompletion("tc1", actions)
	require.Equal(t, &actionpolicy.ReceiptChild{ID: "child-run", Head: "child-head", Count: 2}, done.Child)
	require.Equal(t, []string{"secret"}, done.ChildLabels)
}

type policyTestTool struct {
	cbSkipTool
	name, out string
	calls     int
}

func (t *policyTestTool) Name() string { return t.name }
func (t *policyTestTool) Execute(context.Context, map[string]any) (any, error) {
	t.calls++
	return t.out, nil
}

func signedPolicyRestateRuntime(t *testing.T, rules ...actionpolicy.Rule) (*RestateRuntime, *actionpolicy.MemorySink) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy, err := actionpolicy.NewRuleSet("p", "1", actionpolicy.ResultAllow, rules...)
	require.NoError(t, err)
	sink := actionpolicy.NewMemorySink()
	rt := policyRestateRuntime()
	rt.AgentConfig.ActionPolicy.Policy = policy
	rt.AgentConfig.ActionPolicy.Signer = signer
	rt.AgentConfig.ActionPolicy.Sink = sink
	return rt, sink
}

// expectRunAsyncExecutes expects n RunAsync calls, each running fn at once and
// returning its value from the future.
func expectRunAsyncExecutes(t *testing.T, ctx *mocks.MockContext, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		fut := mocks.NewMockRunAsyncFuture(t)
		var val reflect.Value
		ctx.On("RunAsync", mock.Anything, mock.Anything).Run(func(a mock.Arguments) {
			results := reflect.ValueOf(a.Get(0)).Call([]reflect.Value{reflect.ValueOf(ctx)})
			if !results[1].IsNil() {
				return
			}
			val = results[0]
			if val.Kind() == reflect.Interface && !val.IsNil() {
				val = val.Elem()
			}
		}).Return(fut).Once()
		fut.EXPECT().Result(mock.Anything).Run(func(output any) {
			dest := reflect.ValueOf(output).Elem()
			if val.IsValid() && val.Type().AssignableTo(dest.Type()) {
				dest.Set(val)
			}
		}).Return(nil).Once()
	}
}

// expectContextMethods stubs the context.Context methods policy evaluation reads.
func expectContextMethods(ctx *mocks.MockContext) {
	ctx.EXPECT().Deadline().Return(time.Time{}, false).Maybe()
	ctx.EXPECT().Done().Return(nil).Maybe()
	ctx.EXPECT().Err().Return(nil).Maybe()
	ctx.EXPECT().Value(mock.Anything).Return(nil).Maybe()
}

func receiptOrder(t *testing.T, sink *actionpolicy.MemorySink) ([]string, []actionpolicy.Receipt) {
	t.Helper()
	var order []string
	var bodies []actionpolicy.Receipt
	for _, signed := range sink.Receipts() {
		var body actionpolicy.Receipt
		require.NoError(t, json.Unmarshal(signed.Payload, &body))
		order = append(order, signed.Type+":"+body.Action.ID)
		bodies = append(bodies, body)
	}
	return order, bodies
}

func TestExecuteToolsWithActionPolicy_SequentialSeesEarlierOutcome(t *testing.T) {
	rt, sink := signedPolicyRestateRuntime(t, actionpolicy.Rule{
		ID: "no-pay-after-secret", Class: actionpolicy.ClassContextual, Priority: 10,
		Match:    actionpolicy.And(actionpolicy.Tool("pay"), actionpolicy.SessionHasLabel("secret")),
		Decision: actionpolicy.Deny("secret in session"),
	})
	lookup := &policyTestTool{name: "lookup", out: "the secret"}
	pay := &policyTestTool{name: "pay", out: "paid"}
	ctx := mocks.NewMockContext(t)
	expectContextMethods(ctx)
	expectRunExecutes(ctx, 1)
	input := AgentLoopInput{agentLoopCore: agentLoopCore{RunID: "r"}, Tools: []interfaces.Tool{lookup, pay}}

	results, err := rt.executeToolsWithActionPolicy(restatesdk.WithMockContext(ctx), &input, "mid", 0, []base.ToolCallRequest{
		{ToolCallID: "c1", ToolName: "lookup", ToolKind: types.ToolKindNative},
		{ToolCallID: "c2", ToolName: "pay", ToolKind: types.ToolKindNative},
	}, sdkruntime.ExecutionPolicies{}, func(events.AgentEvent) {}, types.AgentToolExecutionModeSequential)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, 1, lookup.calls)
	require.Zero(t, pay.calls)

	order, bodies := receiptOrder(t, sink)
	require.Equal(t, []string{
		actionpolicy.ReceiptTypeDecision + ":c1", actionpolicy.ReceiptTypeOutcome + ":c1",
		actionpolicy.ReceiptTypeDecision + ":c2", actionpolicy.ReceiptTypeOutcome + ":c2",
	}, order)
	require.Equal(t, actionpolicy.ResultDeny, bodies[2].Decision.Result)
	require.Equal(t, 1, bodies[2].Context.PriorActionCount)
	require.Equal(t, 2, input.actionLedger.session.Count)
}

func TestExecuteToolsWithActionPolicy_ParallelUsesRunAsync(t *testing.T) {
	rt, sink := signedPolicyRestateRuntime(t, actionpolicy.Rule{
		ID: "no-shell", Class: actionpolicy.ClassForbidden, Match: actionpolicy.Tool("shell"),
		Decision: actionpolicy.Deny("blocked"),
	})
	lookup := &policyTestTool{name: "lookup", out: "the secret"}
	pay := &policyTestTool{name: "pay", out: "paid"}
	shell := &policyTestTool{name: "shell", out: "ran"}
	ctx := mocks.NewMockContext(t)
	expectContextMethods(ctx)
	expectRunExecutes(ctx, 1)
	expectRunAsyncExecutes(t, ctx, 4)
	input := AgentLoopInput{agentLoopCore: agentLoopCore{RunID: "r"}, Tools: []interfaces.Tool{lookup, pay, shell}}

	results, err := rt.executeToolsWithActionPolicy(restatesdk.WithMockContext(ctx), &input, "mid", 0, []base.ToolCallRequest{
		{ToolCallID: "c1", ToolName: "lookup", ToolKind: types.ToolKindNative, Args: map[string]any{"id": "7"}},
		{ToolCallID: "c2", ToolName: "pay", ToolKind: types.ToolKindNative},
		{ToolCallID: "c3", ToolName: "shell", ToolKind: types.ToolKindNative},
	}, sdkruntime.ExecutionPolicies{}, func(events.AgentEvent) {}, types.AgentToolExecutionModeParallel)
	require.NoError(t, err)
	require.Len(t, results, 3)
	require.Equal(t, "the secret", results[0].message.Content)
	require.Equal(t, "paid", results[1].message.Content)
	require.Equal(t, 1, lookup.calls)
	require.Equal(t, 1, pay.calls)
	require.Zero(t, shell.calls)

	order, bodies := receiptOrder(t, sink)
	require.Equal(t, []string{
		actionpolicy.ReceiptTypeDecision + ":c1", actionpolicy.ReceiptTypeDecision + ":c2", actionpolicy.ReceiptTypeDecision + ":c3",
		actionpolicy.ReceiptTypeOutcome + ":c1", actionpolicy.ReceiptTypeOutcome + ":c2", actionpolicy.ReceiptTypeOutcome + ":c3",
	}, order)
	digest, err := actionpolicy.DigestJSON(map[string]any{"id": "7"})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.OutcomeExecuted, bodies[3].Outcome.Status)
	require.Equal(t, digest, bodies[3].Outcome.ExecutedArgsDigest)
	require.Equal(t, actionpolicy.DigestText("the secret"), bodies[3].Outcome.ResultDigest)
	require.Equal(t, actionpolicy.OutcomeNotExecuted, bodies[5].Outcome.Status)
	require.Equal(t, actionpolicy.CausePolicyDenied, bodies[5].Outcome.Cause)
	require.Contains(t, input.actionLedger.session.Labels, "secret")
}

type denyPayTool struct{ policyTestTool }

func (t denyPayTool) Authorize(context.Context, map[string]any) (interfaces.ToolAuthorizationDecision, error) {
	return interfaces.ToolAuthorizationDecision{Allow: false, Reason: "no"}, nil
}

func TestExecuteToolsWithActionPolicy_SkipReceipts(t *testing.T) {
	pay := base.ToolCallRequest{ToolCallID: "c1", ToolName: "pay", ToolKind: types.ToolKindNative}

	t.Run("authorization denied", func(t *testing.T) {
		rt, sink := signedPolicyRestateRuntime(t)
		tool := &denyPayTool{policyTestTool: policyTestTool{name: "pay", out: "paid"}}
		ctx := mocks.NewMockContext(t)
		expectContextMethods(ctx)
		expectRunExecutes(ctx, 1)
		input := AgentLoopInput{agentLoopCore: agentLoopCore{RunID: "r"}, Tools: []interfaces.Tool{tool}}
		_, err := rt.executeToolsWithActionPolicy(restatesdk.WithMockContext(ctx), &input, "mid", 0, []base.ToolCallRequest{pay},
			sdkruntime.ExecutionPolicies{}, func(events.AgentEvent) {}, types.AgentToolExecutionModeSequential)
		require.NoError(t, err)
		require.Zero(t, tool.calls)
		_, bodies := receiptOrder(t, sink)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, bodies[1].Outcome.Status)
		require.Equal(t, actionpolicy.CauseAuthorizationDenied, bodies[1].Outcome.Cause)
	})

	t.Run("circuit open", func(t *testing.T) {
		rt, sink := signedPolicyRestateRuntime(t)
		tool := &policyTestTool{name: "pay", out: "paid"}
		cb := base.NewCircuitBreaker(&types.ErrorControlConfig{CircuitBreaker: &types.CircuitBreakerConfig{MaxConsecutiveSameArgs: 1}})
		require.True(t, cb.RecordFailure("pay", nil, time.Now()))
		ctx := mocks.NewMockContext(t)
		expectContextMethods(ctx)
		expectRunExecutes(ctx, 1)
		input := AgentLoopInput{
			agentLoopCore:  agentLoopCore{RunID: "r"},
			Tools:          []interfaces.Tool{tool},
			circuitBreaker: cb,
			circuitNow:     time.Now(),
		}
		_, err := rt.executeToolsWithActionPolicy(restatesdk.WithMockContext(ctx), &input, "mid", 0, []base.ToolCallRequest{pay},
			sdkruntime.ExecutionPolicies{}, func(events.AgentEvent) {}, types.AgentToolExecutionModeSequential)
		require.NoError(t, err)
		require.Zero(t, tool.calls)
		_, bodies := receiptOrder(t, sink)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, bodies[1].Outcome.Status)
		require.Equal(t, actionpolicy.CauseCircuitOpen, bodies[1].Outcome.Cause)
	})

	t.Run("step-up unavailable", func(t *testing.T) {
		rt, sink := signedPolicyRestateRuntime(t, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.StepUp("needs approval"),
		})
		tool := &policyTestTool{name: "pay", out: "paid"}
		ctx := mocks.NewMockContext(t)
		expectContextMethods(ctx)
		expectRunExecutes(ctx, 1)
		input := AgentLoopInput{agentLoopCore: agentLoopCore{RunID: "r"}, Tools: []interfaces.Tool{tool}}
		_, err := rt.executeToolsWithActionPolicy(restatesdk.WithMockContext(ctx), &input, "mid", 0, []base.ToolCallRequest{pay},
			sdkruntime.ExecutionPolicies{}, func(events.AgentEvent) {}, types.AgentToolExecutionModeSequential)
		require.NoError(t, err)
		require.Zero(t, tool.calls)
		_, bodies := receiptOrder(t, sink)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, bodies[1].Outcome.Status)
		require.Equal(t, actionpolicy.CauseApprovalUnavailable, bodies[1].Outcome.Cause)
		require.NotNil(t, bodies[1].Approval)
		require.Equal(t, string(types.ApprovalStatusUnavailable), bodies[1].Approval.Status)
		require.Equal(t, actionpolicy.MethodUnavailable, bodies[1].Approval.Method)
	})

	t.Run("sub-agent depth", func(t *testing.T) {
		rt, sink := signedPolicyRestateRuntime(t)
		tool := &policyTestTool{name: "pay", out: "paid"}
		ctx := mocks.NewMockContext(t)
		expectContextMethods(ctx)
		expectRunExecutes(ctx, 1)
		input := AgentLoopInput{
			agentLoopCore: agentLoopCore{
				RunID: "r", SubAgentDepth: 1, MaxSubAgentDepth: 1,
				SubAgentRoutes: map[string]SubAgentRoute{
					"pay": {Name: "Child", ServiceName: "AgentLoop_Child"},
				},
			},
			Tools: []interfaces.Tool{tool},
		}
		_, err := rt.executeToolsWithActionPolicy(restatesdk.WithMockContext(ctx), &input, "mid", 0, []base.ToolCallRequest{pay},
			sdkruntime.ExecutionPolicies{}, func(events.AgentEvent) {}, types.AgentToolExecutionModeSequential)
		require.NoError(t, err)
		_, bodies := receiptOrder(t, sink)
		require.Equal(t, actionpolicy.OutcomeFailed, bodies[1].Outcome.Status)
		require.Equal(t, actionpolicy.CauseDepthLimit, bodies[1].Outcome.Cause)
		require.Contains(t, bodies[1].Outcome.Error, "maximum nesting depth")
	})
}

func TestPrepareApprovalFromCustomEvent_ActionDeferred(t *testing.T) {
	ev := base.ActionDeferredEvent(types.ActionDeferredRequestValue{ToolCallID: "c1", ToolName: "pay", ApprovalToken: "ar1:awk-1"})
	raw, err := ev.ToJSON()
	require.NoError(t, err)
	decoded, err := events.EventFromJSON(raw)
	require.NoError(t, err)
	req, token, err := prepareApprovalFromCustomEvent(decoded.(*events.AgentCustomEvent))
	require.NoError(t, err)
	require.Equal(t, "ar1:awk-1", token)
	require.Equal(t, types.ApprovalRequestNameDeferral, req.Name)
}
