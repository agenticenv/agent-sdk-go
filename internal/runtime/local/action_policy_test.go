package local

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	testutil "github.com/agenticenv/agent-sdk-go/internal/testing"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/guardrail"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
	"github.com/agenticenv/agent-sdk-go/pkg/logger"
	"github.com/agenticenv/agent-sdk-go/pkg/memory"
	"github.com/stretchr/testify/require"
)

type countingTool struct {
	stubTool
	calls atomic.Int32
	args  map[string]any
}

func (t *countingTool) Execute(_ context.Context, args map[string]any) (any, error) {
	t.calls.Add(1)
	t.args = args
	return t.result, t.execErr
}

func testPolicy(t *testing.T, def actionpolicy.Result, rules ...actionpolicy.Rule) (*actionpolicy.Config, ed25519.PublicKey, *actionpolicy.MemorySink) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy, err := actionpolicy.NewRuleSet("payments", "1", def, rules...)
	require.NoError(t, err)
	sink := actionpolicy.NewMemorySink()
	return &actionpolicy.Config{Policy: policy, AgentID: "agent-1", Signer: signer, Sink: sink}, pub, sink
}

func newPolicyRT(t *testing.T, client interfaces.LLMClient, cfg *actionpolicy.Config) *LocalRuntime {
	t.Helper()
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(runtime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(runtime.AgentConfig{
			LLM:          runtime.AgentLLM{Client: client},
			Limits:       runtime.AgentLimits{MaxIterations: 5, Timeout: 10 * time.Second},
			ActionPolicy: cfg,
		}),
	)
	require.NoError(t, err)
	return rt
}

type countingSessionStore struct {
	loads atomic.Int32
	inner *actionpolicy.MemorySessionStore
}

func newCountingSessionStore() *countingSessionStore {
	return &countingSessionStore{inner: actionpolicy.NewMemorySessionStore()}
}

func (s *countingSessionStore) Load(ctx context.Context, id string) (*actionpolicy.SessionState, error) {
	s.loads.Add(1)
	return s.inner.Load(ctx, id)
}

func (s *countingSessionStore) Save(ctx context.Context, id, prevHead string, state *actionpolicy.SessionState) error {
	return s.inner.Save(ctx, id, prevHead, state)
}

func TestActionPolicy_InputGuardrailBeforeLedger(t *testing.T) {
	const (
		raw       = "secret question"
		rewritten = "redacted question"
	)

	t.Run("rewrite updates intent", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.Defer("needs review"),
		})
		store := newCountingSessionStore()
		cfg.SessionStore = store
		redact, err := guardrail.RegexRedact("pii", "secret", "redacted", guardrail.StageInput)
		require.NoError(t, err)
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		rt.AgentConfig.Guardrails = []guardrail.Guardrail{redact}
		var info *types.ActionApprovalInfo
		_, err = runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: raw, RunID: "run-redact", ConversationID: "conv-redact",
			ApprovalHandler: func(_ context.Context, req *types.ApprovalRequest) {
				value, ok := req.Value.(types.ActionDeferredRequestValue)
				require.True(t, ok)
				info = value.Policy
				require.NoError(t, req.Resolve(types.ActionResolution{
					Status: types.ApprovalStatusApproved, Method: actionpolicy.MethodHuman,
				}))
			},
		})
		require.NoError(t, err)
		require.NotNil(t, info)
		require.Equal(t, rewritten, info.Intent)
		require.NotContains(t, info.Intent, "secret")
		require.NotEmpty(t, sink.Receipts())
		for _, signed := range sink.Receipts() {
			var body actionpolicy.Receipt
			require.NoError(t, json.Unmarshal(signed.Payload, &body))
			require.Equal(t, actionpolicy.DigestText(rewritten), body.Context.IntentDigest)
			require.NotEqual(t, actionpolicy.DigestText(raw), body.Context.IntentDigest)
		}
		require.Equal(t, int32(1), store.loads.Load())
	})

	t.Run("deny skips session load", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		store := newCountingSessionStore()
		cfg.SessionStore = store
		deny, err := guardrail.RegexDeny("pii", "secret", "no", guardrail.StageInput)
		require.NoError(t, err)
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "ok"}}}
		rt := newPolicyRT(t, client, cfg)
		rt.AgentConfig.Guardrails = []guardrail.Guardrail{deny}
		_, err = runLoop(context.Background(), rt, nil, AgentLoopInput{
			UserPrompt: "secret", RunID: "run-deny", ConversationID: "conv-deny",
		})
		require.ErrorIs(t, err, types.ErrGuardrailBlocked)
		require.Equal(t, int32(0), store.loads.Load())
		require.Empty(t, sink.Receipts())
		require.Equal(t, 0, client.call)
	})
}

func TestActionPolicy_DenyDoesNotExecute(t *testing.T) {
	cfg, pub, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "no-shell", Class: actionpolicy.ClassForbidden, Match: actionpolicy.Tool("shell"),
		Decision: actionpolicy.Deny("not allowed"),
	})
	tool := &countingTool{stubTool: stubTool{name: "shell", result: "ran"}}
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "shell"}}},
		{Content: "stopped"},
	}}
	rt := newPolicyRT(t, client, cfg)
	result, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{UserPrompt: "run it", RunID: "run-1"})
	require.NoError(t, err)
	require.Equal(t, "stopped", result.Content)
	require.Equal(t, int32(0), tool.calls.Load())
	require.NotNil(t, result.Actions)
	require.Equal(t, 1, result.Actions.Count)
	require.Equal(t, 1, result.Actions.Denied)
	_, err = actionpolicy.VerifyLedger(sink.Receipts(), actionpolicy.StaticKeys(map[string]crypto.PublicKey{"k1": pub}))
	require.NoError(t, err)
}

func TestActionPolicy_ModifyExecutesReplacementArgs(t *testing.T) {
	cfg, _, _ := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "cap", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
		Decision: actionpolicy.Modify(map[string]any{"amount": 1}, "capped"),
	})
	tool := &countingTool{stubTool: stubTool{name: "pay", result: "ok"}}
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay", Args: map[string]any{"amount": 100}}}},
		{Content: "done"},
	}}
	rt := newPolicyRT(t, client, cfg)
	_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{UserPrompt: "pay", RunID: "run-2"})
	require.NoError(t, err)
	require.Equal(t, int32(1), tool.calls.Load())
	require.Equal(t, 1, tool.args["amount"])
}

func TestActionPolicy_SinkFailureStopsTheRun(t *testing.T) {
	cfg, _, _ := testPolicy(t, actionpolicy.ResultAllow)
	cfg.Sink = errSink{}
	tool := &countingTool{stubTool: stubTool{name: "add", result: "7"}}
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "add"}}},
	}}
	rt := newPolicyRT(t, client, cfg)
	_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{UserPrompt: "add", RunID: "run-3"})
	require.ErrorIs(t, err, types.ErrActionPolicyUnavailable)
	require.Equal(t, int32(0), tool.calls.Load())
}

func TestActionPolicy_DurableDeferWithoutHandlerIsUnavailable(t *testing.T) {
	cfg, pub, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
		ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
		Decision: actionpolicy.Defer("needs review"),
	})
	cfg.DeferTimeout = time.Hour
	tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
		{Content: "skipped"},
	}}
	rt, err := NewLocalRuntime(
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(runtime.AgentSpec{Name: "durable-defer-agent", SystemPrompt: "sys"}),
		WithAgentConfig(runtime.AgentConfig{
			LLM:          runtime.AgentLLM{Client: client},
			Limits:       runtime.AgentLimits{MaxIterations: 5, Timeout: time.Hour},
			ActionPolicy: cfg,
		}),
		WithLocalConfig(&LocalConfig{DataDir: t.TempDir()}),
	)
	require.NoError(t, err)
	t.Cleanup(rt.Close)
	require.NotNil(t, rt.engine)

	handle, err := rt.Run(context.Background(), &runtime.RunRequest{
		UserPrompt: "pay",
		Tools:      []interfaces.Tool{tool},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := handle.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, "skipped", result.Content)
	require.Equal(t, int32(0), tool.calls.Load())

	_, err = actionpolicy.VerifyLedger(sink.Receipts(), actionpolicy.StaticKeys(map[string]crypto.PublicKey{"k1": pub}))
	require.NoError(t, err)
	var outcome *actionpolicy.Receipt
	for _, signed := range sink.Receipts() {
		if signed.Type != actionpolicy.ReceiptTypeOutcome {
			continue
		}
		var body actionpolicy.Receipt
		require.NoError(t, json.Unmarshal(signed.Payload, &body))
		outcome = &body
	}
	require.NotNil(t, outcome)
	require.NotNil(t, outcome.Outcome)
	require.Equal(t, actionpolicy.OutcomeNotExecuted, outcome.Outcome.Status)
	require.Equal(t, actionpolicy.CauseApprovalUnavailable, outcome.Outcome.Cause)
	require.NotNil(t, outcome.Deferral)
	require.Equal(t, actionpolicy.MethodUnavailable, outcome.Deferral.Method)
	require.NotNil(t, outcome.Approval)
	require.Equal(t, string(types.ApprovalRequestNameDeferral), outcome.Approval.Kind)
	require.Equal(t, string(types.ApprovalStatusUnavailable), outcome.Approval.Status)
	require.Equal(t, actionpolicy.MethodUnavailable, outcome.Approval.Method)
}

func outcomeReceipts(t *testing.T, sink *actionpolicy.MemorySink) []actionpolicy.Receipt {
	t.Helper()
	var out []actionpolicy.Receipt
	for _, signed := range sink.Receipts() {
		if signed.Type != actionpolicy.ReceiptTypeOutcome {
			continue
		}
		var body actionpolicy.Receipt
		require.NoError(t, json.Unmarshal(signed.Payload, &body))
		out = append(out, body)
	}
	return out
}

func TestActionPolicy_SkippedAndFailedReceipts(t *testing.T) {
	t.Run("authorization denied", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		tool := authorizerStubLocal{name: "pay", allow: false, reason: "no"}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{UserPrompt: "pay", RunID: "run-auth"})
		require.NoError(t, err)
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseAuthorizationDenied, got[0].Outcome.Cause)
		require.Nil(t, got[0].Approval)
	})

	t.Run("unknown tool", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "ghost"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "ghost", RunID: "run-unknown"})
		require.NoError(t, err)
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseUnknownTool, got[0].Outcome.Cause)
	})

	t.Run("unknown fallback after allow", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		rt := newPolicyRT(t, &seqLLMClient{}, cfg)
		verdict := &base.ActionVerdict{ToolCallID: "c1", Tool: "ghost", Kind: "native", Result: actionpolicy.ResultAllow}
		in := AgentLoopInput{RunID: "run-fallback", actionLedger: &actionLedger{session: actionpolicy.SessionState{ID: "run-fallback"}}}
		res, err := rt.executeSingleTool(context.Background(), in, "m", 0, 0, testToolCall("c1", "ghost"), rt.executionPolicies(), noopEmit, verdict)
		require.NoError(t, err)
		require.NoError(t, rt.recordActionCalls(context.Background(), in, []base.ActionVerdict{*verdict}, []toolResult{res}, "rec"))
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseUnknownTool, got[0].Outcome.Cause)
	})

	t.Run("circuit open", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		tool := &countingTool{stubTool: stubTool{name: "pay", execErr: errors.New("nope")}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c2", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		rt.ToolExecutionMode = types.AgentToolExecutionModeSequential
		rt.AgentConfig.ErrorControl = &types.ErrorControlConfig{CircuitBreaker: &types.CircuitBreakerConfig{MaxConsecutiveSameArgs: 1}}
		rt.AgentConfig.ExecutionConfigs.ToolExecute.MaxAttempts = 1
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{UserPrompt: "pay", RunID: "run-cb"})
		require.NoError(t, err)
		require.Equal(t, int32(1), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 2)
		require.Equal(t, actionpolicy.OutcomeFailed, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[1].Outcome.Status)
		require.Equal(t, actionpolicy.CauseCircuitOpen, got[1].Outcome.Cause)
	})

	t.Run("step-up rejected", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.StepUp("needs approval"),
		})
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: "pay", RunID: "run-reject",
			ApprovalHandler: func(_ context.Context, req *types.ApprovalRequest) {
				require.NoError(t, req.Respond(types.ApprovalStatusRejected))
			},
		})
		require.NoError(t, err)
		require.Equal(t, int32(0), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseApprovalRejected, got[0].Outcome.Cause)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalRequestNameTool), got[0].Approval.Kind)
		require.Equal(t, string(types.ApprovalStatusRejected), got[0].Approval.Status)
		require.Equal(t, actionpolicy.MethodHuman, got[0].Approval.Method)
	})

	t.Run("step-up approved", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.StepUp("needs approval"),
		})
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: "pay", RunID: "run-ok",
			ApprovalHandler: func(_ context.Context, req *types.ApprovalRequest) {
				require.NoError(t, req.Respond(types.ApprovalStatusApproved))
			},
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeExecuted, got[0].Outcome.Status)
		require.Empty(t, got[0].Outcome.Cause)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalStatusApproved), got[0].Approval.Status)
		require.Equal(t, actionpolicy.MethodHuman, got[0].Approval.Method)
	})

	t.Run("step-up unavailable", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.StepUp("needs approval"),
		})
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{UserPrompt: "pay", RunID: "run-unavail"})
		require.NoError(t, err)
		require.Equal(t, int32(0), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseApprovalUnavailable, got[0].Outcome.Cause)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, actionpolicy.MethodUnavailable, got[0].Approval.Method)
	})

	t.Run("step-up timed out", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.StepUp("needs approval"),
		})
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		rt.AgentConfig.Limits.ApprovalTimeout = 30 * time.Millisecond
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: "pay", RunID: "run-timeout", ChannelName: "ch",
		})
		require.NoError(t, err)
		require.Equal(t, int32(0), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseApprovalTimeout, got[0].Outcome.Cause)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalStatusTimedOut), got[0].Approval.Status)
		require.Equal(t, actionpolicy.MethodTimeout, got[0].Approval.Method)
	})

	t.Run("deferral approved", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.Defer("needs review"),
		})
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid", needsApproval: true}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: "pay", RunID: "run-defer-ok",
			ApprovalHandler: func(_ context.Context, req *types.ApprovalRequest) {
				require.NoError(t, req.Resolve(types.ActionResolution{
					Status: types.ApprovalStatusApproved, Method: actionpolicy.MethodHuman, Resolver: "alice", Note: "ok",
				}))
			},
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeExecuted, got[0].Outcome.Status)
		require.NotNil(t, got[0].Deferral)
		require.Equal(t, "needs review", got[0].Deferral.Reason)
		require.Equal(t, actionpolicy.MethodHuman, got[0].Deferral.Method)
		require.False(t, got[0].Deferral.ResolvedAt.IsZero())
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalRequestNameDeferral), got[0].Approval.Kind)
		require.Equal(t, string(types.ApprovalStatusApproved), got[0].Approval.Status)
		require.Equal(t, "alice", got[0].Approval.Resolver)
		require.Equal(t, "ok", got[0].Approval.Note)
	})

	t.Run("deferral rejected", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow, actionpolicy.Rule{
			ID: "review", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.Defer("needs review"),
		})
		tool := &countingTool{stubTool: stubTool{name: "pay", result: "paid"}}
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "pay"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: "pay", RunID: "run-defer-no",
			ApprovalHandler: func(_ context.Context, req *types.ApprovalRequest) {
				require.NoError(t, req.Resolve(types.ActionResolution{
					Status: types.ApprovalStatusRejected, Method: actionpolicy.MethodHuman, Note: "no",
				}))
			},
		})
		require.NoError(t, err)
		require.Equal(t, int32(0), tool.calls.Load())
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeNotExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseDeferralRejected, got[0].Outcome.Cause)
		require.NotNil(t, got[0].Deferral)
		require.Equal(t, actionpolicy.MethodHuman, got[0].Deferral.Method)
		require.NotNil(t, got[0].Approval)
		require.Equal(t, string(types.ApprovalStatusRejected), got[0].Approval.Status)
		require.Equal(t, "no", got[0].Approval.Note)
	})

	t.Run("sub-agent failed", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		childClient := &seqLLMClient{errs: []error{errors.New("child down")}}
		child, err := NewLocalRuntime(
			testNoDurability(),
			WithLogger(logger.NoopLogger()),
			WithAgentSpec(runtime.AgentSpec{Name: "child", SystemPrompt: "sys"}),
			WithAgentConfig(runtime.AgentConfig{
				LLM:    runtime.AgentLLM{Client: childClient},
				Limits: runtime.AgentLimits{MaxIterations: 2, Timeout: 10 * time.Second},
				ExecutionConfigs: runtime.ExecutionConfigs{
					LLM: runtime.ExecutionConfig{MaxAttempts: 1},
				},
			}),
		)
		require.NoError(t, err)
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "research", Args: map[string]any{"query": "q"}}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err = runLoop(context.Background(), rt, []interfaces.Tool{stubTool{name: "research", result: "unused"}}, AgentLoopInput{
			UserPrompt: "go", RunID: "run-sub", MaxSubAgentDepth: 2,
			SubAgentRoutes: map[string]subAgentRoute{"research": {name: "child", runtime: child}},
		})
		require.NoError(t, err)
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeFailed, got[0].Outcome.Status)
		require.Contains(t, got[0].Outcome.Error, "child down")
	})

	t.Run("sub-agent depth limit", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		child, err := NewLocalRuntime(
			testNoDurability(),
			WithLogger(logger.NoopLogger()),
			WithAgentSpec(runtime.AgentSpec{Name: "child", SystemPrompt: "sys"}),
			WithAgentConfig(runtime.AgentConfig{
				LLM:    runtime.AgentLLM{Client: &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "nope"}}}},
				Limits: runtime.AgentLimits{MaxIterations: 2, Timeout: 10 * time.Second},
			}),
		)
		require.NoError(t, err)
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "research"}}},
			{Content: "stopped"},
		}}
		rt := newPolicyRT(t, client, cfg)
		_, err = runLoop(context.Background(), rt, []interfaces.Tool{stubTool{name: "research"}}, AgentLoopInput{
			UserPrompt: "go", RunID: "run-depth", SubAgentDepth: 2, MaxSubAgentDepth: 2,
			SubAgentRoutes: map[string]subAgentRoute{"research": {name: "child", runtime: child}},
		})
		require.NoError(t, err)
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeFailed, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.CauseDepthLimit, got[0].Outcome.Cause)
		require.Contains(t, got[0].Outcome.Error, "maximum nesting depth")
	})

	t.Run("save memory digests", func(t *testing.T) {
		cfg, _, sink := testPolicy(t, actionpolicy.ResultAllow)
		cfg.Classifier = actionpolicy.NewClassifier("c", actionpolicy.ClassifierConfig{
			Unclassified: []string{},
			Patterns:     map[string]*regexp.Regexp{"note": regexp.MustCompile(`memory`)},
		})
		store := testutil.NewInmemMemory()
		memCfg := memory.DefaultConfig(store)
		client := &seqLLMClient{responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{
				ToolCallID: "c1", ToolName: types.SaveMemoryToolName,
				Args: map[string]any{types.MemoryToolParamText: "favorite color is blue"},
			}}},
			{Content: "saved"},
		}}
		rt := newPolicyRT(t, client, cfg)
		rt.AgentConfig.Memory = runtime.AgentMemory{Config: &memCfg}
		tool := stubKindTool{stubTool: stubTool{name: types.SaveMemoryToolName}, kind: types.ToolKindMemory}
		_, err := runLoop(context.Background(), rt, []interfaces.Tool{tool}, AgentLoopInput{
			UserPrompt: "remember", RunID: "run-mem", MemoryScope: interfaces.MemoryScope{UserID: "u1"},
		})
		require.NoError(t, err)
		got := outcomeReceipts(t, sink)
		require.Len(t, got, 1)
		require.Equal(t, actionpolicy.OutcomeExecuted, got[0].Outcome.Status)
		require.Equal(t, actionpolicy.DigestText("memory saved"), got[0].Outcome.ResultDigest)
		digest, err := actionpolicy.DigestJSON(map[string]any{types.MemoryToolParamText: "favorite color is blue"})
		require.NoError(t, err)
		require.Equal(t, digest, got[0].Outcome.ExecutedArgsDigest)
		require.Contains(t, got[0].Ledger.Labels, "note")
	})
}

type errSink struct{}

func (errSink) Write(context.Context, actionpolicy.SignedReceipt) error {
	return context.DeadlineExceeded
}
