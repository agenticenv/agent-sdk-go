package aarm_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func TestR5_ReceiptsForAllDecisionsIncludeRequiredFields(t *testing.T) {
	cases := []struct {
		name     string
		want     actionpolicy.Result
		def      actionpolicy.Result
		rule     *actionpolicy.Rule
		tool     string
		wantCall int32
	}{
		{name: "ALLOW", want: actionpolicy.ResultAllow, def: actionpolicy.ResultAllow, tool: "echo", wantCall: 1},
		{name: "DENY", want: actionpolicy.ResultDeny, def: actionpolicy.ResultAllow, tool: "shell", rule: &actionpolicy.Rule{
			ID: "no-shell", Class: actionpolicy.ClassForbidden,
			Match: actionpolicy.Tool("shell"), Decision: actionpolicy.Deny("blocked"),
		}},
		{name: "MODIFY", want: actionpolicy.ResultModify, def: actionpolicy.ResultAllow, tool: "pay", wantCall: 1, rule: &actionpolicy.Rule{
			ID: "cap", Class: actionpolicy.ClassStandard, Priority: 1,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Modify(map[string]any{"amount": 1}, "capped"),
		}},
		{name: "STEP_UP", want: actionpolicy.ResultStepUp, def: actionpolicy.ResultAllow, tool: "pay", wantCall: 1, rule: &actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.StepUp("approve"),
		}},
		{name: "DEFER", want: actionpolicy.ResultDefer, def: actionpolicy.ResultAllow, tool: "pay", wantCall: 1, rule: &actionpolicy.Rule{
			ID: "hold", Class: actionpolicy.ClassStandard, Priority: 1,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Defer("review"),
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var env *policyEnv
			if tc.rule == nil {
				env = newPolicyEnv(t, tc.def)
			} else {
				env = newPolicyEnv(t, tc.def, *tc.rule)
			}
			tool := newCountingTool(tc.tool, "ok")
			llm := newScriptedLLM(
				toolCallResponse("c1", tc.tool, map[string]any{"amount": 9, "message": "hi", "cmd": "id"}),
				textResponse("done"),
			)
			extra := []agent.Option{}
			switch tc.want {
			case actionpolicy.ResultStepUp:
				extra = append(extra, agent.WithApprovalHandler(func(_ context.Context, req *agent.ApprovalRequest) {
					require.NoError(t, respondApproval(req, agent.ApprovalStatusApproved))
				}))
			case actionpolicy.ResultDefer:
				extra = append(extra, agent.WithApprovalHandler(func(_ context.Context, req *agent.ApprovalRequest) {
					require.NoError(t, resolveDeferral(req, agent.ApprovalStatusApproved))
				}))
			}
			a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, extra...)
			mustRunAs(t, a, "do the action", testRequester)
			require.Equal(t, tc.wantCall, tool.Calls())

			receipts := decodeReceipts(t, env)
			decisions := receiptsOfType(receipts, actionpolicy.ReceiptTypeDecision)
			outcomes := receiptsOfType(receipts, actionpolicy.ReceiptTypeOutcome)
			require.Len(t, decisions, 1)
			require.Len(t, outcomes, 1)
			require.Equal(t, tc.want, decisions[0].body.Decision.Result)
			require.Equal(t, tc.want, outcomes[0].body.Decision.Result)
			for _, receipt := range receipts {
				require.Equal(t, tc.tool, receipt.body.Action.Tool)
				require.False(t, receipt.body.Action.Timestamp.IsZero())
				require.Equal(t, testAgentID, receipt.body.Identity.AgentID)
				require.Equal(t, testKeyID, receipt.body.Identity.KeyID)
				require.Equal(t, testRequester.Principal, receipt.body.Identity.Principal)
				require.Equal(t, testRequester.Service, receipt.body.Identity.Service)
				require.Equal(t, testRequester.Roles, receipt.body.Identity.Roles)
				require.Equal(t, testRequester.Scopes, receipt.body.Identity.Scopes)
				require.Equal(t, env.policy.Version(), receipt.body.Decision.PolicyVersion)
				require.Equal(t, env.policy.Hash(), receipt.body.Decision.PolicyHash)
				require.NotEmpty(t, receipt.body.Decision.PolicyVersion)
				require.NotEmpty(t, receipt.body.Decision.PolicyHash)
			}
		})
	}

	t.Run("delegation chain", func(t *testing.T) {
		childEnv := newPolicyEnv(t, actionpolicy.ResultAllow)
		childEnv.cfg.AgentID = "aarm-child"
		childTool := newCountingTool("echo", "ok")
		childLLM := newScriptedLLM(
			toolCallResponse("ch1", "echo", map[string]any{"message": "from-child"}),
			textResponse("child done"),
		)
		child := newPolicyAgent(t, childLLM, childEnv.cfg, []interfaces.Tool{childTool}, agent.WithName("Kid"))

		parentEnv := newPolicyEnv(t, actionpolicy.ResultAllow)
		parentLLM := newScriptedLLM(
			toolCallResponse("p1", subAgentToolName(child.Name), map[string]any{"query": "ask child"}),
			textResponse("parent done"),
		)
		parent := newPolicyAgent(t, parentLLM, parentEnv.cfg, nil, agent.WithSubAgents(child))
		mustRunAs(t, parent, "delegate the work", testRequester)

		require.Equal(t, int32(1), childTool.Calls())
		childReceipts := decodeReceipts(t, childEnv)
		require.NotEmpty(t, childReceipts)
		for _, receipt := range childReceipts {
			require.NotEmpty(t, receipt.body.Identity.Delegation)
			require.Equal(t, testAgentID, receipt.body.Identity.Delegation[0].AgentID)
			require.Equal(t, "aarm-child", receipt.body.Identity.AgentID)
			require.False(t, receipt.body.Action.Timestamp.IsZero())
			require.Equal(t, childEnv.policy.Version(), receipt.body.Decision.PolicyVersion)
			require.Equal(t, childEnv.policy.Hash(), receipt.body.Decision.PolicyHash)
			require.Equal(t, testRequester.Principal, receipt.body.Identity.Principal)
			require.Equal(t, testRequester.Roles, receipt.body.Identity.Roles)
			require.Equal(t, testRequester.Scopes, receipt.body.Identity.Scopes)
		}
	})
}

func TestR5_SignatureVerifiesOffline(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow)
	tool := newCountingTool("echo", "ok")
	llm := newScriptedLLM(
		toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
	mustRunAs(t, a, "echo hi", testRequester)

	require.NotEmpty(t, env.sink.Receipts())
	for _, signed := range env.sink.Receipts() {
		body, err := actionpolicy.VerifyReceipt(signed, env.keys())
		require.NoError(t, err)
		require.NotNil(t, body)
		require.Equal(t, testAgentID, body.Identity.AgentID)
		require.Equal(t, testKeyID, body.Identity.KeyID)
		require.False(t, body.Action.Timestamp.IsZero())
	}
	_, err := actionpolicy.VerifyLedger(env.sink.Receipts(), env.keys())
	require.NoError(t, err)
}

func TestR5_TamperFailsVerification(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow)
	tool := newCountingTool("echo", "ok")
	llm := newScriptedLLM(
		toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
	mustRunAs(t, a, "echo hi", testRequester)

	signed := env.sink.Receipts()[0]
	_, err := actionpolicy.VerifyReceipt(signed, env.keys())
	require.NoError(t, err)

	t.Run("requester context", func(t *testing.T) {
		tampered := signed
		body := decodePayload(t, signed)
		body.Identity.Principal = "mallory"
		payload, err := actionpolicy.CanonicalJSON(actionpolicy.PrepareReceipt(body))
		require.NoError(t, err)
		tampered.Payload = payload
		_, err = actionpolicy.VerifyReceipt(tampered, env.keys())
		require.Error(t, err)
	})

	t.Run("policy hash", func(t *testing.T) {
		tampered := signed
		body := decodePayload(t, signed)
		body.Decision.PolicyHash = "00"
		payload, err := actionpolicy.CanonicalJSON(actionpolicy.PrepareReceipt(body))
		require.NoError(t, err)
		tampered.Payload = payload
		_, err = actionpolicy.VerifyReceipt(tampered, env.keys())
		require.Error(t, err)
	})
}

func TestR5_DeferredReceiptHasResolutionFields(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "hold-pay", Class: actionpolicy.ClassStandard, Priority: 1,
		Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Defer("needs review"),
	})
	tool := newCountingTool("pay", "paid")
	llm := newScriptedLLM(
		toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithApprovalHandler(
		func(_ context.Context, req *agent.ApprovalRequest) {
			require.NoError(t, resolveDeferral(req, agent.ApprovalStatusApproved))
		},
	))
	mustRunAs(t, a, "pay 10", testRequester)

	outcomes := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeOutcome)
	require.Len(t, outcomes, 1)
	require.NotNil(t, outcomes[0].body.Deferral)
	require.Equal(t, "needs review", outcomes[0].body.Deferral.Reason)
	require.Equal(t, actionpolicy.MethodHuman, outcomes[0].body.Deferral.Method)
	require.False(t, outcomes[0].body.Deferral.ResolvedAt.IsZero())
}
