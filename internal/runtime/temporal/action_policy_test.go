package temporal

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/agenticenv/agent-sdk-go/internal/events"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func policyWorkflowRuntime(t *testing.T, def actionpolicy.Result, rules ...actionpolicy.Rule) (*TemporalRuntime, *actionpolicy.MemorySink) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy, err := actionpolicy.NewRuleSet("payments", "1", def, rules...)
	require.NoError(t, err)
	sink := actionpolicy.NewMemorySink()
	rt := testRuntimeForWorkflow(t)
	rt.ToolExecutionMode = types.AgentToolExecutionModeSequential
	rt.AgentConfig.ActionPolicy = &actionpolicy.Config{Policy: policy, AgentID: "agent-1", Signer: signer, Sink: sink}
	return rt, sink
}

func newPolicyWorkflowEnv(rt *TemporalRuntime, calls ...ToolCallRequest) *testsuite.TestWorkflowEnvironment {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(rt.AgentWorkflow)
	env.RegisterActivity(rt.AgentActionSessionActivity)
	env.RegisterActivity(rt.AgentActionGateActivity)
	env.RegisterActivity(rt.AgentActionRecordActivity)
	var llmCalls int
	env.OnActivity(rt.AgentLLMActivity, mock.Anything, mock.Anything).Return(func(context.Context, AgentLLMInput) (*AgentLLMResult, error) {
		llmCalls++
		if llmCalls == 1 {
			return &AgentLLMResult{Content: "calling", ToolCalls: calls}, nil
		}
		return &AgentLLMResult{Content: "done"}, nil
	})
	env.OnActivity(rt.AgentToolAuthorizeActivity, mock.Anything, mock.Anything).Return(AgentToolAuthorizeResult{Allowed: true}, nil).Maybe()
	return env
}

func receiptBodies(t *testing.T, sink *actionpolicy.MemorySink, typ string) []actionpolicy.Receipt {
	t.Helper()
	var out []actionpolicy.Receipt
	for _, signed := range sink.Receipts() {
		if signed.Type != typ {
			continue
		}
		var body actionpolicy.Receipt
		require.NoError(t, json.Unmarshal(signed.Payload, &body))
		out = append(out, body)
	}
	return out
}

func TestAgentWorkflow_ActionPolicy_RequesterAndExecObservation(t *testing.T) {
	adminOnly := actionpolicy.Rule{
		ID: "admin-only", Class: actionpolicy.ClassForbidden,
		Match:    actionpolicy.And(actionpolicy.Tool("pay"), actionpolicy.Not(actionpolicy.RequesterHasRole("admin"))),
		Decision: actionpolicy.Deny("admins only"),
	}
	cases := []struct {
		name     string
		roles    []string
		executed bool
	}{
		{name: "admin runs the tool", roles: []string{"admin"}, executed: true},
		{name: "non-admin is denied", roles: nil, executed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow, adminOnly)
			env := newPolicyWorkflowEnv(rt, testWorkflowToolCall("c1", "pay", "", map[string]any{"amount": 5}))
			var executed bool
			env.OnActivity(rt.AgentActionToolExecuteActivity, mock.Anything, mock.Anything).Return(
				func(_ context.Context, in AgentActionToolExecuteInput) (base.ActionToolOutput, error) {
					executed = true
					require.Equal(t, "alice", in.Action.Run.Requester.Principal)
					require.Equal(t, "pay", in.Action.Call.Tool)
					require.NotEmpty(t, in.Action.GatedDigest)
					return base.ActionToolOutput{Content: "paid", ResultDigest: actionpolicy.DigestText("paid"), ResultLabels: []string{"pii"}}, nil
				}).Maybe()

			env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{
				UserPrompt: "pay", RunID: "run-1",
				Action: base.ActionRunContext{Requester: actionpolicy.Requester{Principal: "alice", Roles: tc.roles, Verified: true}},
			})
			require.True(t, env.IsWorkflowCompleted())
			var result types.AgentRunResult
			require.NoError(t, env.GetWorkflowResult(&result))
			require.Equal(t, tc.executed, executed)

			decisions := receiptBodies(t, sink, actionpolicy.ReceiptTypeDecision)
			require.Len(t, decisions, 1)
			require.Equal(t, "alice", decisions[0].Identity.Principal)
			outcomes := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
			require.Len(t, outcomes, 1)
			if tc.executed {
				require.Equal(t, actionpolicy.OutcomeExecuted, outcomes[0].Outcome.Status)
				require.NotEmpty(t, outcomes[0].Outcome.ExecutedArgsDigest)
				require.Contains(t, result.Actions.Labels, "pii")
			} else {
				require.Equal(t, actionpolicy.OutcomeNotExecuted, outcomes[0].Outcome.Status)
				require.Equal(t, actionpolicy.CausePolicyDenied, outcomes[0].Outcome.Cause)
			}
		})
	}
}

func TestAgentWorkflow_ActionPolicy_DeferResolution(t *testing.T) {
	review := actionpolicy.Rule{
		ID: "review", Class: actionpolicy.ClassStandard, Priority: 1,
		Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Defer("needs review"),
	}
	custom := []events.AgentEventType{events.AgentEventTypeCustom}
	cases := []struct {
		name       string
		eventTypes []events.AgentEventType
		resolution *types.ActionResolution
		timeout    bool
		executed   bool
		cause      string
		method     string
	}{
		{name: "human approval runs without tool approval", eventTypes: custom,
			resolution: &types.ActionResolution{Status: types.ApprovalStatusApproved, Method: actionpolicy.MethodHuman}, executed: true},
		{name: "rejected", eventTypes: custom,
			resolution: &types.ActionResolution{Status: types.ApprovalStatusRejected, Method: actionpolicy.MethodHuman, Note: "no"},
			cause:      actionpolicy.CauseDeferralRejected, method: actionpolicy.MethodHuman},
		{name: "timed out", eventTypes: custom, timeout: true,
			cause: actionpolicy.CauseDeferralTimeout, method: actionpolicy.MethodTimeout},
		{name: "no custom events is unavailable",
			cause: actionpolicy.CauseApprovalUnavailable, method: actionpolicy.MethodUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow, review)
			rt.AgentConfig.ActionPolicy.DeferTimeout = time.Minute
			call := testWorkflowToolCall("c1", "pay", "", nil)
			call.NeedsApproval = true
			env := newPolicyWorkflowEnv(rt, call)
			var deferred, executed bool
			env.OnActivity(rt.AgentActionDeferralActivity, mock.Anything, mock.Anything).Return(
				func(_ context.Context, in AgentActionDeferralInput) (types.ActionResolution, error) {
					deferred = true
					require.Equal(t, "c1", in.Value.ToolCallID)
					require.Equal(t, "needs review", in.Value.Reason)
					if tc.timeout {
						return types.ActionResolution{}, temporal.NewTimeoutError(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, nil)
					}
					return *tc.resolution, nil
				}).Maybe()
			env.OnActivity(rt.AgentActionToolExecuteActivity, mock.Anything, mock.Anything).Return(
				func(context.Context, AgentActionToolExecuteInput) (base.ActionToolOutput, error) {
					executed = true
					return base.ActionToolOutput{Content: "paid"}, nil
				}).Maybe()

			env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{UserPrompt: "pay", RunID: "run-d", EventTypes: tc.eventTypes})
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tc.eventTypes != nil, deferred)
			require.Equal(t, tc.executed, executed)

			outcomes := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
			require.Len(t, outcomes, 1)
			if tc.executed {
				require.Equal(t, actionpolicy.OutcomeExecuted, outcomes[0].Outcome.Status)
				require.NotNil(t, outcomes[0].Deferral)
				require.Equal(t, actionpolicy.MethodHuman, outcomes[0].Deferral.Method)
				require.False(t, outcomes[0].Deferral.ResolvedAt.IsZero())
				require.NotNil(t, outcomes[0].Approval)
				require.Equal(t, string(types.ApprovalStatusApproved), outcomes[0].Approval.Status)
				require.Equal(t, actionpolicy.MethodHuman, outcomes[0].Approval.Method)
				return
			}
			require.Equal(t, actionpolicy.OutcomeNotExecuted, outcomes[0].Outcome.Status)
			require.Equal(t, tc.cause, outcomes[0].Outcome.Cause)
			require.NotNil(t, outcomes[0].Deferral)
			require.Equal(t, tc.method, outcomes[0].Deferral.Method)
			require.NotNil(t, outcomes[0].Approval)
			require.Equal(t, tc.method, outcomes[0].Approval.Method)
		})
	}
}

func TestAgentWorkflow_ActionPolicy_SubAgentInheritsContext(t *testing.T) {
	rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow)
	env := newPolicyWorkflowEnv(rt, testWorkflowToolCall("tc1", "research", types.ToolKindSubAgent, map[string]any{"query": "find it"}))
	env.OnWorkflow(rt.AgentWorkflow, mock.Anything, mock.Anything).Return(
		func(ctx workflow.Context, in AgentWorkflowInput) (*types.AgentRunResult, error) {
			if in.RootWorkflowID == "" {
				return rt.AgentWorkflow(ctx, in)
			}
			require.Equal(t, "alice", in.Action.Requester.Principal)
			require.Equal(t, "root task", in.Action.Intent)
			require.Equal(t, "find it", in.Action.Task)
			require.Len(t, in.Action.Delegation, 1)
			require.Equal(t, actionpolicy.Hop{AgentID: "agent-1", AgentName: "WorkflowTestAgent", RunID: "run-p", ActionID: "tc1"}, in.Action.Delegation[0])
			return &types.AgentRunResult{Content: "child done", Actions: &types.ActionSummary{
				SessionID: "child-run", LedgerHead: "child-head", Count: 2, Labels: []string{"secret"},
			}}, nil
		})

	env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{
		UserPrompt: "root task", RunID: "run-p", MaxSubAgentDepth: 2,
		SubAgentRoutes: map[string]SubAgentRoute{"research": {Name: "researcher", TaskQueue: "child-tq"}},
		Action:         base.ActionRunContext{Requester: actionpolicy.Requester{Principal: "alice"}},
	})
	require.True(t, env.IsWorkflowCompleted())
	var result types.AgentRunResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Contains(t, result.Actions.Labels, "secret")

	outcomes := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
	require.Len(t, outcomes, 1)
	require.Equal(t, &actionpolicy.ReceiptChild{ID: "child-run", Head: "child-head", Count: 2}, outcomes[0].Child)
}

func TestAgentWorkflow_ActionPolicy_SequentialSeesEarlierOutcome(t *testing.T) {
	noPayAfterPII := actionpolicy.Rule{
		ID: "no-pay-after-pii", Class: actionpolicy.ClassContextual, Priority: 10,
		Match:    actionpolicy.And(actionpolicy.Tool("pay"), actionpolicy.SessionHasLabel("pii")),
		Decision: actionpolicy.Deny("pii in session"),
	}
	rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow, noPayAfterPII)
	env := newPolicyWorkflowEnv(rt,
		testWorkflowToolCall("c1", "lookup", "", nil),
		testWorkflowToolCall("c2", "pay", "", nil),
	)
	var executed []string
	env.OnActivity(rt.AgentActionToolExecuteActivity, mock.Anything, mock.Anything).Return(
		func(_ context.Context, in AgentActionToolExecuteInput) (base.ActionToolOutput, error) {
			executed = append(executed, in.Tool.ToolName)
			return base.ActionToolOutput{Content: "ok", ResultDigest: actionpolicy.DigestText("ok"), ResultLabels: []string{"pii"}}, nil
		}).Maybe()

	env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{UserPrompt: "go", RunID: "run-s"})
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{"lookup"}, executed)

	var order []string
	for _, signed := range sink.Receipts() {
		var body actionpolicy.Receipt
		require.NoError(t, json.Unmarshal(signed.Payload, &body))
		order = append(order, signed.Type+":"+body.Action.ID)
	}
	require.Equal(t, []string{
		actionpolicy.ReceiptTypeDecision + ":c1", actionpolicy.ReceiptTypeOutcome + ":c1",
		actionpolicy.ReceiptTypeDecision + ":c2", actionpolicy.ReceiptTypeOutcome + ":c2",
	}, order)
	decisions := receiptBodies(t, sink, actionpolicy.ReceiptTypeDecision)
	require.Equal(t, actionpolicy.ResultDeny, decisions[1].Decision.Result)
	require.Equal(t, 1, decisions[1].Context.PriorActionCount)
}

func TestAgentWorkflow_ActionPolicy_SkipReceipts(t *testing.T) {
	stepUp := actionpolicy.Rule{
		ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
		Decision: actionpolicy.StepUp("needs approval"),
	}
	newEnv := func(rt *TemporalRuntime, authorize AgentToolAuthorizeResult, calls ...ToolCallRequest) *testsuite.TestWorkflowEnvironment {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterWorkflow(rt.AgentWorkflow)
		env.RegisterActivity(rt.AgentActionSessionActivity)
		env.RegisterActivity(rt.AgentActionGateActivity)
		env.RegisterActivity(rt.AgentActionRecordActivity)
		var llmCalls int
		env.OnActivity(rt.AgentLLMActivity, mock.Anything, mock.Anything).Return(func(context.Context, AgentLLMInput) (*AgentLLMResult, error) {
			llmCalls++
			if llmCalls == 1 {
				return &AgentLLMResult{Content: "calling", ToolCalls: calls}, nil
			}
			return &AgentLLMResult{Content: "done"}, nil
		})
		env.OnActivity(rt.AgentToolAuthorizeActivity, mock.Anything, mock.Anything).Return(authorize, nil).Maybe()
		return env
	}

	t.Run("authorization denied", func(t *testing.T) {
		rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow)
		env := newEnv(rt, AgentToolAuthorizeResult{Allowed: false, Reason: "no"}, testWorkflowToolCall("c1", "pay", "", nil))
		env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{UserPrompt: "pay", RunID: "run-auth"})
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		got := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseAuthorizationDenied, got[0].Outcome.Cause)
	})

	t.Run("step-up rejected", func(t *testing.T) {
		rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow, stepUp)
		call := testWorkflowToolCall("c1", "pay", "", nil)
		env := newEnv(rt, AgentToolAuthorizeResult{Allowed: true}, call)
		env.OnActivity(rt.AgentToolApprovalActivity, mock.Anything, mock.Anything).Return(types.ApprovalStatusRejected, nil)
		env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{UserPrompt: "pay", RunID: "run-reject"})
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		got := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseApprovalRejected, got[0].Outcome.Cause)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalStatusRejected), got[0].Approval.Status)
		require.Equal(t, actionpolicy.MethodHuman, got[0].Approval.Method)
	})

	t.Run("step-up approved", func(t *testing.T) {
		rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow, stepUp)
		call := testWorkflowToolCall("c1", "pay", "", nil)
		env := newEnv(rt, AgentToolAuthorizeResult{Allowed: true}, call)
		env.OnActivity(rt.AgentToolApprovalActivity, mock.Anything, mock.Anything).Return(types.ApprovalStatusApproved, nil)
		env.OnActivity(rt.AgentActionToolExecuteActivity, mock.Anything, mock.Anything).Return(base.ActionToolOutput{Content: "paid"}, nil)
		env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{UserPrompt: "pay", RunID: "run-ok"})
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		got := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeExecuted, got[0].Outcome.Status)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalStatusApproved), got[0].Approval.Status)
	})

	t.Run("circuit open", func(t *testing.T) {
		rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow)
		rt.AgentConfig.ErrorControl = &types.ErrorControlConfig{CircuitBreaker: &types.CircuitBreakerConfig{MaxConsecutiveSameArgs: 1}}
		rt.AgentConfig.ExecutionConfigs.ToolExecute.MaxAttempts = 1
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterWorkflow(rt.AgentWorkflow)
		env.RegisterActivity(rt.AgentActionSessionActivity)
		env.RegisterActivity(rt.AgentActionGateActivity)
		env.RegisterActivity(rt.AgentActionRecordActivity)
		var llmCalls int
		env.OnActivity(rt.AgentLLMActivity, mock.Anything, mock.Anything).Return(func(context.Context, AgentLLMInput) (*AgentLLMResult, error) {
			llmCalls++
			if llmCalls <= 2 {
				id := "c1"
				if llmCalls == 2 {
					id = "c2"
				}
				return &AgentLLMResult{ToolCalls: []ToolCallRequest{testWorkflowToolCall(id, "pay", "", nil)}}, nil
			}
			return &AgentLLMResult{Content: "done"}, nil
		})
		env.OnActivity(rt.AgentToolAuthorizeActivity, mock.Anything, mock.Anything).Return(AgentToolAuthorizeResult{Allowed: true}, nil).Maybe()
		var execs int
		env.OnActivity(rt.AgentActionToolExecuteActivity, mock.Anything, mock.Anything).Return(
			func(context.Context, AgentActionToolExecuteInput) (base.ActionToolOutput, error) {
				execs++
				return base.ActionToolOutput{}, context.DeadlineExceeded
			}).Maybe()
		env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{UserPrompt: "pay", RunID: "run-cb"})
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		require.Equal(t, 1, execs)
		got := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
		require.Len(t, got, 2)
		require.Equal(t, actionpolicy.OutcomeFailed, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[1].Outcome.Status)
		require.Equal(t, actionpolicy.CauseCircuitOpen, got[1].Outcome.Cause)
	})

	t.Run("sub-agent depth", func(t *testing.T) {
		rt, sink := policyWorkflowRuntime(t, actionpolicy.ResultAllow)
		call := testWorkflowToolCall("c1", "research", types.ToolKindSubAgent, map[string]any{"query": "q"})
		env := newEnv(rt, AgentToolAuthorizeResult{Allowed: true}, call)
		env.ExecuteWorkflow(rt.AgentWorkflow, AgentWorkflowInput{
			UserPrompt: "go", RunID: "run-depth", SubAgentDepth: 1, MaxSubAgentDepth: 1,
			SubAgentRoutes: map[string]SubAgentRoute{"research": {Name: "researcher", TaskQueue: "child"}},
		})
		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		got := receiptBodies(t, sink, actionpolicy.ReceiptTypeOutcome)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeFailed, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseDepthLimit, got[0].Outcome.Cause)
		require.Contains(t, got[0].Outcome.Error, "maximum nesting depth")
	})
}

type secretTool struct{ fpTool }

func (secretTool) Execute(context.Context, map[string]any) (any, error) { return "the secret", nil }

func TestAgentActionToolExecuteActivity_ReturnsObservation(t *testing.T) {
	rt, _ := policyWorkflowRuntime(t, actionpolicy.ResultAllow)
	rt.AgentConfig.ActionPolicy.Classifier = actionpolicy.NewClassifier("c", actionpolicy.ClassifierConfig{
		Unclassified: []string{},
		Patterns:     map[string]*regexp.Regexp{"secret": regexp.MustCompile(`secret`)},
	})
	wireTestToolsResolver(rt, []interfaces.Tool{secretTool{fpTool{name: "lookup"}}})
	args := map[string]any{"id": "7"}
	digest, err := actionpolicy.DigestJSON(args)
	require.NoError(t, err)

	env := newActivityTestEnv(t)
	env.RegisterActivity(rt.AgentActionToolExecuteActivity)
	val, err := env.ExecuteActivity(rt.AgentActionToolExecuteActivity, AgentActionToolExecuteInput{
		Tool:   AgentToolExecuteInput{ToolName: "lookup", Args: args, ToolCallID: "c1", RunID: "run-1"},
		Action: base.ActionExecContext{RunID: "run-1", GatedDigest: digest, Call: base.ActionCall{ID: "c1", Tool: "lookup", Args: args}},
	})
	require.NoError(t, err)
	var out base.ActionToolOutput
	require.NoError(t, val.Get(&out))
	require.Equal(t, "the secret", out.Content)
	require.Equal(t, actionpolicy.DigestText("the secret"), out.ResultDigest)
	require.Equal(t, digest, out.ExecutedArgsDigest)
	require.Equal(t, []string{"secret"}, out.ResultLabels)
}

func TestPrepareApprovalFromCustomEvent_ActionDeferred(t *testing.T) {
	ev := base.ActionDeferredEvent(types.ActionDeferredRequestValue{
		ToolCallID: "c1", ToolName: "pay", ApprovalToken: "ar1:dG9r", Reason: "needs review",
	})
	raw, err := ev.ToJSON()
	require.NoError(t, err)
	decoded, err := events.EventFromJSON(raw)
	require.NoError(t, err)
	custom := decoded.(*events.AgentCustomEvent)

	req, token, err := prepareApprovalFromCustomEvent(custom)
	require.NoError(t, err)
	require.Equal(t, "ar1:dG9r", token)
	require.Equal(t, types.ApprovalRequestNameDeferral, req.Name)
	require.Equal(t, "needs review", req.Value.(types.ActionDeferredRequestValue).Reason)

	id, ok := approvalToolCallIDOf(custom)
	require.True(t, ok)
	require.Equal(t, "c1", id)
}
