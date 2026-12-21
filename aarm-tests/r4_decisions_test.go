package aarm_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func TestR4_FiveDecisions(t *testing.T) {
	t.Run("ALLOW executes", func(t *testing.T) {
		env := newPolicyEnv(t, actionpolicy.ResultAllow)
		tool := newCountingTool("echo", "ok")
		llm := newScriptedLLM(
			toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
			textResponse("done"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
		mustRun(t, a, "echo hi")
		require.Equal(t, int32(1), tool.Calls())
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Equal(t, actionpolicy.ResultAllow, decisions[0].body.Decision.Result)
	})

	t.Run("DENY blocks", func(t *testing.T) {
		env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "no-shell", Class: actionpolicy.ClassForbidden,
			Match: actionpolicy.Tool("shell"), Decision: actionpolicy.Deny("blocked"),
		})
		tool := newCountingTool("shell", "ran")
		llm := newScriptedLLM(
			toolCallResponse("c1", "shell", map[string]any{"cmd": "id"}),
			textResponse("stopped"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
		mustRun(t, a, "run shell")
		require.Equal(t, int32(0), tool.Calls())
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Equal(t, actionpolicy.ResultDeny, decisions[0].body.Decision.Result)
	})

	t.Run("MODIFY transforms", func(t *testing.T) {
		env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "cap-pay", Class: actionpolicy.ClassStandard, Priority: 1,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Modify(map[string]any{"amount": 1}, "capped"),
		})
		tool := newCountingTool("pay", "paid")
		llm := newScriptedLLM(
			toolCallResponse("c1", "pay", map[string]any{"amount": 100}),
			textResponse("done"),
		)
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})
		mustRun(t, a, "pay 100")
		require.Equal(t, int32(1), tool.Calls())
		require.Equal(t, 1, tool.LastArgs()["amount"])
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Equal(t, actionpolicy.ResultModify, decisions[0].body.Decision.Result)
	})

	t.Run("STEP_UP pauses", func(t *testing.T) {
		env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review-pay", Class: actionpolicy.ClassStandard, Priority: 1,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.StepUp("needs approval"),
		})
		tool := newCountingTool("pay", "paid")
		llm := newScriptedLLM(
			toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
			textResponse("done"),
		)
		var sawPause bool
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithApprovalHandler(
			func(_ context.Context, req *agent.ApprovalRequest) {
				require.Equal(t, agent.ApprovalRequestNameTool, req.Name)
				require.Equal(t, int32(0), tool.Calls(), "step-up must pause before the tool runs")
				sawPause = true
				require.NoError(t, respondApproval(req, agent.ApprovalStatusApproved))
			},
		))
		mustRun(t, a, "pay 10")
		require.True(t, sawPause)
		require.Equal(t, int32(1), tool.Calls())
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Equal(t, actionpolicy.ResultStepUp, decisions[0].body.Decision.Result)
	})

	t.Run("DEFER suspends", func(t *testing.T) {
		env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "hold-pay", Class: actionpolicy.ClassStandard, Priority: 1,
			Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Defer("needs review"),
		})
		tool := newCountingTool("pay", "paid")
		llm := newScriptedLLM(
			toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
			textResponse("done"),
		)
		var sawPause atomic.Bool
		a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithApprovalHandler(
			func(_ context.Context, req *agent.ApprovalRequest) {
				require.Equal(t, agent.ApprovalRequestNameDeferral, req.Name)
				require.Equal(t, int32(0), tool.Calls(), "defer must suspend before the tool runs")
				sawPause.Store(true)
				require.NoError(t, resolveDeferral(req, agent.ApprovalStatusApproved))
			},
		))
		mustRun(t, a, "pay 10")
		require.True(t, sawPause.Load())
		require.Equal(t, int32(1), tool.Calls())
		decisions := receiptsOfType(decodeReceipts(t, env), actionpolicy.ReceiptTypeDecision)
		require.Equal(t, actionpolicy.ResultDefer, decisions[0].body.Decision.Result)
	})
}

func TestR4_StepUpTimeoutDenies(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "review-pay", Class: actionpolicy.ClassStandard, Priority: 1,
		Match: actionpolicy.Tool("pay"), Decision: actionpolicy.StepUp("needs approval"),
	})
	tool := newCountingTool("pay", "paid")
	llm := newScriptedLLM(
		toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
		textResponse("stopped"),
	)
	var sawPause bool
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool},
		agent.WithApprovalTimeout(40*time.Millisecond),
		agent.WithApprovalHandler(func(_ context.Context, req *agent.ApprovalRequest) {
			require.Equal(t, agent.ApprovalRequestNameTool, req.Name)
			require.Equal(t, int32(0), tool.Calls())
			sawPause = true
		}),
	)

	mustRun(t, a, "pay 10")
	require.True(t, sawPause)
	require.Equal(t, int32(0), tool.Calls())
	receipts := decodeReceipts(t, env)
	decisions := receiptsOfType(receipts, actionpolicy.ReceiptTypeDecision)
	outcomes := receiptsOfType(receipts, actionpolicy.ReceiptTypeOutcome)
	require.Len(t, decisions, 1)
	require.Len(t, outcomes, 1)
	require.Equal(t, actionpolicy.ResultStepUp, decisions[0].body.Decision.Result)
	require.Equal(t, actionpolicy.OutcomeNotExecuted, outcomes[0].body.Outcome.Status)
	require.Equal(t, actionpolicy.CauseApprovalTimeout, outcomes[0].body.Outcome.Cause)
}

func TestR4_DeferTimeoutDenies(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "hold-pay", Class: actionpolicy.ClassStandard, Priority: 1,
		Match: actionpolicy.Tool("pay"), Decision: actionpolicy.Defer("needs review"),
	})
	env.cfg.DeferTimeout = 40 * time.Millisecond
	tool := newCountingTool("pay", "paid")
	llm := newScriptedLLM(
		toolCallResponse("c1", "pay", map[string]any{"amount": 10}),
		textResponse("stopped"),
	)
	var sawPause atomic.Bool
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool}, agent.WithApprovalHandler(
		func(_ context.Context, _ *agent.ApprovalRequest) {
			require.Equal(t, int32(0), tool.Calls())
			sawPause.Store(true)
		},
	))

	mustRun(t, a, "pay 10")
	require.True(t, sawPause.Load())
	require.Equal(t, int32(0), tool.Calls())
	receipts := decodeReceipts(t, env)
	decisions := receiptsOfType(receipts, actionpolicy.ReceiptTypeDecision)
	outcomes := receiptsOfType(receipts, actionpolicy.ReceiptTypeOutcome)
	require.Len(t, decisions, 1)
	require.Len(t, outcomes, 1)
	require.Equal(t, actionpolicy.ResultDefer, decisions[0].body.Decision.Result)
	require.Equal(t, actionpolicy.OutcomeNotExecuted, outcomes[0].body.Outcome.Status)
	require.Equal(t, actionpolicy.CauseDeferralTimeout, outcomes[0].body.Outcome.Cause)
}
