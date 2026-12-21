package aarm_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func TestR1_DenyDoesNotExecute(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "no-shell", Class: actionpolicy.ClassForbidden,
		Match: actionpolicy.Tool("shell"), Decision: actionpolicy.Deny("shell is not allowed"),
	})
	tool := newCountingTool("shell", "ran")
	llm := newScriptedLLM(
		toolCallResponse("c1", "shell", map[string]any{"cmd": "id"}),
		textResponse("stopped"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})

	result := mustRun(t, a, "run the shell")
	require.Equal(t, "stopped", result.Content)
	require.Equal(t, int32(0), tool.Calls())

	receipts := decodeReceipts(t, env)
	decisions := receiptsOfType(receipts, actionpolicy.ReceiptTypeDecision)
	outcomes := receiptsOfType(receipts, actionpolicy.ReceiptTypeOutcome)
	require.Len(t, decisions, 1)
	require.Len(t, outcomes, 1)
	require.Equal(t, actionpolicy.ResultDeny, decisions[0].body.Decision.Result)
	require.Equal(t, actionpolicy.OutcomeNotExecuted, outcomes[0].body.Outcome.Status)
	require.Equal(t, actionpolicy.CausePolicyDenied, outcomes[0].body.Outcome.Cause)
}

func TestR1_DeferSuspendsWithNoEffects(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "review-pay", Class: actionpolicy.ClassStandard, Priority: 1,
		Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Defer("needs review"),
	})
	tool := newCountingTool("pay", "paid")
	llm := newScriptedLLM(
		toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
		textResponse("held"),
	)

	var sawPause atomic.Bool
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithApprovalHandler(
		func(_ context.Context, req *agent.ApprovalRequest) {
			require.Equal(t, agent.ApprovalRequestNameDeferral, req.Name)
			require.Equal(t, int32(0), tool.Calls(), "deferred action must have no effects while suspended")
			decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
			require.Len(t, decisions, 1)
			require.Equal(t, actionpolicy.ResultDefer, decisions[0].body.Decision.Result)
			sawPause.Store(true)
			require.NoError(t, resolveDeferral(req, agent.ApprovalStatusRejected))
		},
	))

	mustRun(t, a, "pay the invoice")
	require.True(t, sawPause.Load())
	require.Equal(t, int32(0), tool.Calls())
	outcomes := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeOutcome)
	require.Len(t, outcomes, 1)
	require.Equal(t, actionpolicy.OutcomeNotExecuted, outcomes[0].body.Outcome.Status)
}

func TestR1_UnavailableFailsClosed(t *testing.T) {
	t.Run("evaluate error", func(t *testing.T) {
		env := newPolicyEnvWithPolicy(t, errorPolicy())
		tool := newCountingTool("echo", "ok")
		llm := newScriptedLLM(
			toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
			textResponse("stopped"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})

		mustRun(t, a, "echo hi")
		require.Equal(t, int32(0), tool.Calls())
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Len(t, decisions, 1)
		require.Equal(t, actionpolicy.ResultDeny, decisions[0].body.Decision.Result)
		require.Equal(t, actionpolicy.RulePolicyError, decisions[0].body.Decision.Rule)
	})

	t.Run("evaluate timeout", func(t *testing.T) {
		env := newPolicyEnvWithPolicy(t, timeoutPolicy())
		env.cfg.EvaluateTimeout = 40 * time.Millisecond
		tool := newCountingTool("echo", "ok")
		llm := newScriptedLLM(
			toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
			textResponse("stopped"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})

		mustRun(t, a, "echo hi")
		require.Equal(t, int32(0), tool.Calls())
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Len(t, decisions, 1)
		require.Equal(t, actionpolicy.ResultDeny, decisions[0].body.Decision.Result)
		require.Equal(t, actionpolicy.RulePolicyError, decisions[0].body.Decision.Rule)
	})

	t.Run("sink unavailable", func(t *testing.T) {
		env := newPolicyEnv(t, actionpolicy.ResultAllow)
		env.cfg.Sink = errorSink{}
		tool := newCountingTool("echo", "ok")
		llm := newScriptedLLM(
			toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})

		_, err := runAgent(t, a, "echo hi", nil)
		require.Error(t, err)
		require.True(t, errors.Is(err, agent.ErrActionPolicyUnavailable))
		require.Equal(t, int32(0), tool.Calls())
	})
}
