package aarm_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func TestR6_PrincipalsAndSessionsAttributed(t *testing.T) {
	alice := actionpolicy.Requester{
		Principal: "alice", Roles: []string{"operator"}, Scopes: []string{"refund:write"}, Verified: true,
	}
	bob := actionpolicy.Requester{
		Principal: "bob", Roles: []string{"auditor"}, Scopes: []string{"refund:read"}, Verified: true,
	}

	runAs := func(t *testing.T, requester actionpolicy.Requester) []decodedReceipt {
		t.Helper()
		env := newPolicyEnv(t, actionpolicy.ResultAllow)
		tool := newCountingTool("echo", "ok")
		llm := newScriptedLLM(
			toolCallResponse("c1", "echo", map[string]any{"message": requester.Principal}),
			textResponse("done"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithName(agentName(t)+"-"+requester.Principal))
		mustRunAs(t, a, "echo "+requester.Principal, requester)
		return decodeReceipts(t, env)
	}

	aliceReceipts := runAs(t, alice)
	bobReceipts := runAs(t, bob)
	require.NotEmpty(t, aliceReceipts)
	require.NotEmpty(t, bobReceipts)

	aliceSession := aliceReceipts[0].body.Context.SessionID
	bobSession := bobReceipts[0].body.Context.SessionID
	require.NotEmpty(t, aliceSession)
	require.NotEmpty(t, bobSession)
	require.NotEqual(t, aliceSession, bobSession)

	for _, receipt := range aliceReceipts {
		require.Equal(t, testAgentID, receipt.body.Identity.AgentID)
		require.Equal(t, testKeyID, receipt.body.Identity.KeyID)
		require.Equal(t, "alice", receipt.body.Identity.Principal)
		require.Equal(t, []string{"operator"}, receipt.body.Identity.Roles)
		require.Equal(t, []string{"refund:write"}, receipt.body.Identity.Scopes)
		require.Equal(t, aliceSession, receipt.body.Context.SessionID)
	}
	for _, receipt := range bobReceipts {
		require.Equal(t, testAgentID, receipt.body.Identity.AgentID)
		require.Equal(t, testKeyID, receipt.body.Identity.KeyID)
		require.Equal(t, "bob", receipt.body.Identity.Principal)
		require.Equal(t, []string{"auditor"}, receipt.body.Identity.Roles)
		require.Equal(t, []string{"refund:read"}, receipt.body.Identity.Scopes)
		require.Equal(t, bobSession, receipt.body.Context.SessionID)
	}
}

func TestR6_DeferredActionKeepsOriginalIdentity(t *testing.T) {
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

	receipts := decodeReceipts(t, env)
	require.NotEmpty(t, receipts)
	for _, receipt := range receipts {
		require.Equal(t, testAgentID, receipt.body.Identity.AgentID)
		require.Equal(t, testKeyID, receipt.body.Identity.KeyID)
		require.Equal(t, testRequester.Principal, receipt.body.Identity.Principal)
		require.Equal(t, testRequester.Roles, receipt.body.Identity.Roles)
		require.Equal(t, testRequester.Scopes, receipt.body.Identity.Scopes)
	}
	outcomes := receiptsOfType(receipts, actionpolicy.ReceiptTypeOutcome)
	require.Len(t, outcomes, 1)
	require.Equal(t, actionpolicy.OutcomeExecuted, outcomes[0].body.Outcome.Status)
}

type boundAgentKeys struct {
	actionpolicy.KeyResolver
	agentID string
}

func (b boundAgentKeys) AgentID(string) (string, error) {
	return b.agentID, nil
}

func TestR6_ReceiptsCryptographicallyBoundToAgentIdentity(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow)
	tool := newCountingTool("echo", "ok")
	llm := newScriptedLLM(
		toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
	mustRunAs(t, a, "echo hi", testRequester)

	receipts := env.sink.Receipts()
	require.NotEmpty(t, receipts)

	matched := boundAgentKeys{KeyResolver: env.keys(), agentID: testAgentID}
	mismatched := boundAgentKeys{KeyResolver: env.keys(), agentID: "other-agent"}
	for _, signed := range receipts {
		body, err := actionpolicy.VerifyReceipt(signed, matched)
		require.NoError(t, err)
		require.Equal(t, testAgentID, body.Identity.AgentID)
		require.Equal(t, testKeyID, body.Identity.KeyID)

		_, err = actionpolicy.VerifyReceipt(signed, mismatched)
		require.Error(t, err)
	}
}
