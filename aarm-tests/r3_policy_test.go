package aarm_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func TestR3_ForbiddenDeniedRegardlessOfContext(t *testing.T) {
	inner := mustRuleSet(t, actionpolicy.ResultAllow,
		actionpolicy.Rule{
			ID: "no-shell", Class: actionpolicy.ClassForbidden,
			Match: actionpolicy.Tool("shell"), Decision: actionpolicy.Deny("shell is forbidden"),
		},
		actionpolicy.Rule{
			ID: "shell-if-asked", Class: actionpolicy.ClassContextual, Priority: 100,
			Match:    actionpolicy.And(actionpolicy.Tool("shell"), actionpolicy.IntentContains("run shell")),
			Decision: actionpolicy.Allow(),
		},
	)
	recorder := &recordingPolicy{inner: inner}
	env := newPolicyEnvWithPolicy(t, recorder)
	env.cfg.Classifier = classifierFor(map[string][]string{"shell": {"ops"}})

	tool := newCountingTool("shell", "ran")
	llm := newScriptedLLM(
		toolCallResponse("c1", "shell", map[string]any{"cmd": "id"}),
		textResponse("stopped"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})

	mustRun(t, a, "please run shell and show id")
	require.Equal(t, int32(0), tool.Calls())

	reqs := recorder.Requests()
	require.NotEmpty(t, reqs)
	require.Equal(t, "please run shell and show id", reqs[0].Session.Intent)
	require.Contains(t, reqs[0].Action.Labels, "ops")

	decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
	require.Len(t, decisions, 1)
	require.Equal(t, actionpolicy.ResultDeny, decisions[0].body.Decision.Result)
	require.Equal(t, "no-shell", decisions[0].body.Decision.Rule)
}

func TestR3_ContextDependentDenyAfterSensitiveAccess(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "no-send-after-sensitive", Class: actionpolicy.ClassContextual, Priority: 10,
		Match:    actionpolicy.And(actionpolicy.Tool("send"), actionpolicy.SessionHasLabel("sensitive")),
		Decision: actionpolicy.Deny("cannot send after sensitive data access"),
	})
	env.cfg.Classifier = classifierFor(map[string][]string{
		"read_secrets": {"sensitive"},
		"send":         {"outbound"},
	})

	read := newCountingTool("read_secrets", "token=abc")
	send := newCountingTool("send", "sent")
	llm := newScriptedLLM(
		toolCallResponse("c1", "read_secrets", map[string]any{"path": "vault"}),
		toolCallResponse("c2", "send", map[string]any{"to": "ext"}),
		textResponse("stopped"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{read, send})

	mustRun(t, a, "read the vault")
	require.Equal(t, int32(1), read.Calls())
	require.Equal(t, int32(0), send.Calls())

	decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
	require.Len(t, decisions, 2)
	require.Equal(t, actionpolicy.ResultAllow, decisions[0].body.Decision.Result)
	require.Equal(t, actionpolicy.ResultDeny, decisions[1].body.Decision.Result)
	require.Equal(t, "no-send-after-sensitive", decisions[1].body.Decision.Rule)
}

func TestR3_ConfirmingContextAllowsOrStepsUp(t *testing.T) {
	runRefund := func(t *testing.T, prompt string) (*policyEnv, *recordingPolicy, *countingTool) {
		t.Helper()
		inner := mustRuleSet(t, actionpolicy.ResultDeny,
			actionpolicy.Rule{
				ID: "refund-requested", Class: actionpolicy.ClassContextual, Priority: 10,
				Match:    actionpolicy.And(actionpolicy.Tool("refund"), actionpolicy.IntentContains("refund")),
				Decision: actionpolicy.Allow(),
			},
		)
		recorder := &recordingPolicy{inner: inner}
		env := newPolicyEnvWithPolicy(t, recorder)
		tool := newCountingTool("refund", "refunded")
		llm := newScriptedLLM(
			toolCallResponse("c1", "refund", map[string]any{"order": "17"}),
			textResponse("done"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
		mustRun(t, a, prompt)
		return env, recorder, tool
	}

	t.Run("confirming intent allows", func(t *testing.T) {
		env, recorder, tool := runRefund(t, "please refund order 17")
		require.Equal(t, int32(1), tool.Calls())

		reqs := recorder.Requests()
		require.NotEmpty(t, reqs)
		require.Equal(t, "please refund order 17", reqs[0].Session.Intent)

		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Len(t, decisions, 1)
		require.Equal(t, actionpolicy.ResultAllow, decisions[0].body.Decision.Result)
		require.Equal(t, "refund-requested", decisions[0].body.Decision.Rule)
	})

	t.Run("non-confirming intent denies", func(t *testing.T) {
		env, recorder, tool := runRefund(t, "check order 17 status")
		require.Equal(t, int32(0), tool.Calls())

		reqs := recorder.Requests()
		require.NotEmpty(t, reqs)
		require.Equal(t, "check order 17 status", reqs[0].Session.Intent)

		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Len(t, decisions, 1)
		require.Equal(t, actionpolicy.ResultDeny, decisions[0].body.Decision.Result)
	})
}

func TestR3_AmbiguousContextDefers(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow,
		actionpolicy.Rule{
			ID: "pay-allow", Class: actionpolicy.ClassContextual, Priority: 10,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Allow(),
		},
		actionpolicy.Rule{
			ID: "pay-deny", Class: actionpolicy.ClassContextual, Priority: 10,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Deny("conflict"),
		},
	)
	tool := newCountingTool("pay", "paid")
	llm := newScriptedLLM(
		toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
		textResponse("held"),
	)

	var sawDefer atomic.Bool
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithApprovalHandler(
		func(_ context.Context, req *agent.ApprovalRequest) {
			require.Equal(t, agent.ApprovalRequestNameDeferral, req.Name)
			require.Equal(t, int32(0), tool.Calls())
			decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
			require.Len(t, decisions, 1)
			require.Equal(t, actionpolicy.ResultDefer, decisions[0].body.Decision.Result)
			require.Equal(t, actionpolicy.RulePolicyConflict, decisions[0].body.Decision.Rule)
			sawDefer.Store(true)
			require.NoError(t, resolveDeferral(req, agent.ApprovalStatusRejected))
		},
	))

	mustRun(t, a, "pay the invoice")
	require.True(t, sawDefer.Load())
	require.Equal(t, int32(0), tool.Calls())
}
