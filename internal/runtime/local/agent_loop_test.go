package local

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agenticenv/agent-sdk-go/internal/events"
	"github.com/agenticenv/agent-sdk-go/internal/hooks"
	sdkruntime "github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	testutil "github.com/agenticenv/agent-sdk-go/internal/testing"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/guardrail"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
	ifmocks "github.com/agenticenv/agent-sdk-go/pkg/interfaces/mocks"
	"github.com/agenticenv/agent-sdk-go/pkg/logger"
	"github.com/agenticenv/agent-sdk-go/pkg/memory"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newLoopRT builds a LocalRuntime with the given LLM client and optional tools.
func newLoopRT(t *testing.T, maxIter int, client interfaces.LLMClient, tools ...interfaces.Tool) (*LocalRuntime, []interfaces.Tool) {
	t.Helper()
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: client},
			Limits: sdkruntime.AgentLimits{MaxIterations: maxIter, Timeout: 10 * time.Second},
		}),
	)
	require.NoError(t, err)
	return rt, tools
}

func runLoop(ctx context.Context, rt *LocalRuntime, tools []interfaces.Tool, in AgentLoopInput) (*AgentLoopResult, error) {
	if len(in.Tools) == 0 {
		in.Tools = tools
	}
	return rt.executeAgentLoop(ctx, in)
}

func loopToolsInput(tools []interfaces.Tool) AgentLoopInput {
	return AgentLoopInput{Tools: tools}
}

// stubKindTool is a stubTool with an explicit ToolKind for telemetry tests.
type stubKindTool struct {
	stubTool
	kind types.ToolKind
}

func (t stubKindTool) ToolKind() types.ToolKind { return t.kind }

// testToolCall builds a ToolCallRequest with ToolKind set (matches stubTool → native).
func testToolCall(toolCallID, toolName string) base.ToolCallRequest {
	return base.ToolCallRequest{
		ToolCallID: toolCallID,
		ToolName:   toolName,
		ToolKind:   types.ToolKindNative,
	}
}

func testToolCallNeedsApproval(toolCallID, toolName string) base.ToolCallRequest {
	tc := testToolCall(toolCallID, toolName)
	tc.NeedsApproval = true
	return tc
}

// noopEmit discards all events.
func noopEmit(_ events.AgentEvent) {}

// captureEmit returns an emit function and a pointer to the captured events slice.
func captureEmit() (func(events.AgentEvent), *[]events.AgentEvent) {
	var evs []events.AgentEvent
	return func(ev events.AgentEvent) { evs = append(evs, ev) }, &evs
}

// ---------------------------------------------------------------------------
// executeAgentLoop — basic paths
// ---------------------------------------------------------------------------

func TestExecuteAgentLoop_SimpleTextResponse(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "hello world"}},
	}
	rt, _ := newLoopRT(t, 5, client)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "hi"})
	require.NoError(t, err)
	require.Equal(t, "hello world", result.Content)
}

func TestExecuteAgentLoop_MemoryRecallAndStore(t *testing.T) {
	store := testutil.NewInmemMemory()
	memCfg := memory.DefaultConfig(store)
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "I will be concise."}},
	}

	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "mem-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: client},
			Memory: sdkruntime.AgentMemory{Config: &memCfg},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 10 * time.Second},
		}),
	)
	require.NoError(t, err)

	scope := interfaces.MemoryScope{UserID: "u1"}
	_, err = store.Store(context.Background(), scope, interfaces.MemoryRecord{
		Text: "User prefers concise answers",
		Kind: memory.KindPreference,
	})
	require.NoError(t, err)

	result, err := rt.executeAgentLoop(context.Background(), AgentLoopInput{
		UserPrompt:  "What style do I prefer?",
		MemoryScope: scope,
	})
	require.NoError(t, err)
	require.Equal(t, "I will be concise.", result.Content)
	require.Equal(t, int64(1), result.Telemetry.Storage.TotalMemoryRecalls)
	require.Equal(t, int64(0), result.Telemetry.Storage.TotalMemoryStores)
}

func TestExecuteAgentLoop_MemoryAlwaysRunEndStore(t *testing.T) {
	store := testutil.NewInmemMemory()
	memCfg := memory.DefaultConfig(store)
	memCfg.Store.Mode = memory.StoreModeAlways
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{Content: "done"},
			{Content: `{"memories":[{"text":"greeting","kind":"note"}]}`},
		},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "mem-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: client},
			Memory: sdkruntime.AgentMemory{Config: &memCfg},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 10 * time.Second},
		}),
	)
	require.NoError(t, err)
	scope := interfaces.MemoryScope{UserID: "u1"}
	result, err := rt.executeAgentLoop(context.Background(), AgentLoopInput{
		UserPrompt:  "hello",
		MemoryScope: scope,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Telemetry.Storage.TotalMemoryStores)

	entries, err := store.Load(context.Background(), scope, "", memCfg.Recall.RecencyLoadOptions()...)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "greeting", entries[0].Text)
}

func TestExecuteAgentLoop_OnDemandSaveMemoryTool(t *testing.T) {
	store := testutil.NewInmemMemory()
	memCfg := memory.DefaultConfig(store)
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{
				ToolCallID: "c1",
				ToolName:   types.SaveMemoryToolName,
				Args:       map[string]any{types.MemoryToolParamText: "favorite color is blue"},
			}}},
			{Content: "saved"},
		},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "mem-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: client},
			Memory: sdkruntime.AgentMemory{Config: &memCfg},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 10 * time.Second},
		}),
	)
	require.NoError(t, err)
	scope := interfaces.MemoryScope{UserID: "u1"}
	tool := stubKindTool{
		stubTool: stubTool{name: types.SaveMemoryToolName},
		kind:     types.ToolKindMemory,
	}
	result, err := rt.executeAgentLoop(context.Background(), AgentLoopInput{
		UserPrompt:  "remember my color",
		MemoryScope: scope,
		Tools:       []interfaces.Tool{tool},
	})
	require.NoError(t, err)
	require.Equal(t, "saved", result.Content)
	require.Equal(t, int64(1), result.Telemetry.Storage.TotalMemoryStores)
	entries, err := store.Load(context.Background(), scope, "", memCfg.Recall.RecencyLoadOptions()...)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "favorite color is blue", entries[0].Text)
}

func TestExecuteAgentLoop_LLMError(t *testing.T) {
	client := &seqLLMClient{errs: []error{errors.New("llm fail")}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: client},
			Limits: sdkruntime.AgentLimits{MaxIterations: 5, Timeout: 10 * time.Second},
			ExecutionConfigs: sdkruntime.ExecutionConfigs{
				LLM: sdkruntime.ExecutionConfig{MaxAttempts: 1},
			},
		}),
	)
	require.NoError(t, err)

	_, err = runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "hi"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "llm fail")
}

func TestExecuteAgentLoop_OnLLMFailure_FallbackModel(t *testing.T) {
	primary := &seqLLMClient{errs: []error{errors.New("primary down")}}
	fallback := &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "from fallback"}}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: primary},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 10 * time.Second},
			ExecutionConfigs: sdkruntime.ExecutionConfigs{
				LLM: sdkruntime.ExecutionConfig{MaxAttempts: 1},
			},
			NamedLLMClients: map[string]interfaces.LLMClient{"cheap": fallback},
			ErrorControl: &types.ErrorControlConfig{
				FallbackLLMClient: "cheap",
				Hooks: types.AgentErrorHooks{
					OnLLMFailure: func(context.Context, types.LLMFailureInfo) types.ErrorControlDecision {
						return types.ErrorControlDecision{Action: types.ErrorControlFallbackModel}
					},
				},
			},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "hi"})
	require.NoError(t, err)
	require.Equal(t, "from fallback", result.Content)
}

func TestExecuteAgentLoop_OnLLMFailure_FallbackMissingAborts(t *testing.T) {
	primary := &seqLLMClient{errs: []error{errors.New("primary down")}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: primary},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 10 * time.Second},
			ExecutionConfigs: sdkruntime.ExecutionConfigs{
				LLM: sdkruntime.ExecutionConfig{MaxAttempts: 1},
			},
			ErrorControl: &types.ErrorControlConfig{
				Hooks: types.AgentErrorHooks{
					OnLLMFailure: func(context.Context, types.LLMFailureInfo) types.ErrorControlDecision {
						return types.ErrorControlDecision{Action: types.ErrorControlFallbackModel}
					},
				},
			},
		}),
	)
	require.NoError(t, err)

	_, err = runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "hi"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "primary down")
}

func TestExecuteAgentLoop_DefaultMaxIterations(t *testing.T) {
	// When MaxIterations = 0 the loop defaults to 10.
	// The client returns a text response on the first call so it exits immediately.
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "early exit"}},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: client},
			Limits: sdkruntime.AgentLimits{MaxIterations: 0, Timeout: 10 * time.Second},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "hi"})
	require.NoError(t, err)
	require.Equal(t, "early exit", result.Content)
}

func TestExecuteAgentLoop_ToolCallThenFinalAnswer(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "add"}}},
			{Content: "sum is 7"},
		},
	}
	tool := stubTool{name: "add", result: "7"}
	rt, tools := newLoopRT(t, 5, client, tool)

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "add"})
	require.NoError(t, err)
	require.Equal(t, "sum is 7", result.Content)
}

func TestExecuteAgentLoop_ToolTelemetry_Success(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "ok"}}},
			{Content: "done"},
		},
	}
	okTool := stubTool{name: "ok", result: "1"}
	rt, tools := newLoopRT(t, 5, client, okTool)

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.NotNil(t, result.Telemetry)
	require.Equal(t, int64(1), result.Telemetry.Tools.TotalCalls)
	require.Equal(t, int64(0), result.Telemetry.Tools.FailedCalls)
	require.Equal(t, int64(1), result.Telemetry.Tools.Breakdown["ok"])
}

func TestExecuteAgentLoop_ToolTelemetry_ExecError(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "bad"}}},
			{Content: "done"},
		},
	}
	badTool := stubTool{name: "bad", execErr: errors.New("boom")}
	rt, tools := newLoopRT(t, 5, client, badTool)

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.NotNil(t, result.Telemetry)
	require.Equal(t, int64(1), result.Telemetry.Tools.TotalCalls)
	require.Equal(t, int64(1), result.Telemetry.Tools.FailedCalls)
	require.Equal(t, int64(1), result.Telemetry.Tools.FailedBreakdown["bad"])
}

func TestExecuteAgentLoop_ToolTelemetry_SkipsNonCountableKind(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "delegate"}}},
			{Content: "done"},
		},
	}
	tool := stubKindTool{stubTool: stubTool{name: "delegate", result: "ok"}, kind: types.ToolKindSubAgent}
	rt, tools := newLoopRT(t, 5, client, tool)

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.NotNil(t, result.Telemetry)
	require.Equal(t, int64(0), result.Telemetry.Tools.TotalCalls)
}

func TestExecuteAgentLoop_MaxIterationsForcesFinalCall(t *testing.T) {
	// With maxIter=1 and the only LLM response returning a tool call, the loop
	// must fire a second "forced final" LLM call (skipTools=true) and return its content.
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "add"}}},
			{Content: "forced final answer"},
		},
	}
	tool := stubTool{name: "add", result: "7"}
	rt, tools := newLoopRT(t, 1, client, tool)

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "add"})
	require.NoError(t, err)
	require.Equal(t, "forced final answer", result.Content)
}

func TestExecuteAgentLoop_OnMaxIterations_ExtendIterations(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "add"}}},
			{Content: "after extend"},
		},
	}
	tool := stubTool{name: "add", result: "7"}
	rt, tools := newLoopRT(t, 1, client, tool)
	rt.AgentConfig.ErrorControl = &types.ErrorControlConfig{
		Hooks: types.AgentErrorHooks{
			OnMaxIterationsExceeded: func(_ context.Context, info types.MaxIterationsInfo) types.ErrorControlDecision {
				require.Equal(t, 1, info.MaxIterations)
				require.Equal(t, "add", info.LastAction)
				return types.ErrorControlDecision{Action: types.ErrorControlExtendIterations, ExtraIterations: 1}
			},
		},
	}

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "add"})
	require.NoError(t, err)
	require.Equal(t, "after extend", result.Content)
	require.Equal(t, int64(1), result.Telemetry.Tools.TotalCalls)
}

func TestExecuteAgentLoop_OnMaxIterations_SecondGrantCapped(t *testing.T) {
	var hookCalls int
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "add"}}},
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c2", ToolName: "add"}}},
			{Content: "capped final"},
		},
	}
	tool := stubTool{name: "add", result: "7"}
	rt, tools := newLoopRT(t, 1, client, tool)
	rt.AgentConfig.ErrorControl = &types.ErrorControlConfig{
		Hooks: types.AgentErrorHooks{
			OnMaxIterationsExceeded: func(context.Context, types.MaxIterationsInfo) types.ErrorControlDecision {
				hookCalls++
				return types.ErrorControlDecision{Action: types.ErrorControlExtendIterations, ExtraIterations: 1}
			},
		},
	}

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "add"})
	require.NoError(t, err)
	require.Equal(t, "capped final", result.Content)
	require.Equal(t, 1, hookCalls)
	require.Equal(t, types.FinishReasonMaxIterations, result.Telemetry.Run.FinishReason)
}

func TestExecuteAgentLoop_CircuitBreaker_SkipsAfterConsecutiveFailures(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "boom", Args: map[string]any{"n": 1}}}},
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c2", ToolName: "boom", Args: map[string]any{"n": 1}}}},
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c3", ToolName: "boom", Args: map[string]any{"n": 1}}}},
			{Content: "stopped looping"},
		},
	}
	tool := stubTool{name: "boom", execErr: errors.New("always")}
	rt, tools := newLoopRT(t, 5, client, tool)
	rt.AgentConfig.ErrorControl = &types.ErrorControlConfig{
		CircuitBreaker: &types.CircuitBreakerConfig{MaxConsecutiveSameArgs: 2},
	}

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.Equal(t, "stopped looping", result.Content)
	require.Equal(t, int64(3), result.Telemetry.Tools.TotalCalls)
	require.Equal(t, int64(2), result.Telemetry.Tools.FailedCalls)
}

func TestExecuteAgentLoop_CircuitBreaker_UnderThresholdDoesNotSkip(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "boom", Args: map[string]any{"n": 1}}}},
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c2", ToolName: "boom", Args: map[string]any{"n": 1}}}},
			{Content: "still executing"},
		},
	}
	tool := stubTool{name: "boom", execErr: errors.New("always")}
	rt, tools := newLoopRT(t, 5, client, tool)
	rt.AgentConfig.ErrorControl = &types.ErrorControlConfig{
		CircuitBreaker: &types.CircuitBreakerConfig{MaxConsecutiveSameArgs: 3},
	}

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.Equal(t, "still executing", result.Content)
	require.Equal(t, int64(2), result.Telemetry.Tools.TotalCalls)
	require.Equal(t, int64(2), result.Telemetry.Tools.FailedCalls)
}

func TestExecuteAgentLoop_UnknownToolContinues(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "ghost"}}},
			{Content: "continued"},
		},
	}
	rt, tools := newLoopRT(t, 5, client)

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.Equal(t, "continued", result.Content)
	require.Equal(t, int64(0), result.Telemetry.Tools.TotalCalls)
}

func TestExecuteAgentLoop_OnLLMFailure_SeesReason(t *testing.T) {
	rateErr := &interfaces.LLMError{
		Reason:     interfaces.LLMReasonRateLimit,
		StatusCode: 429,
		Err:        errors.New("quota"),
	}
	var sawReason interfaces.LLMFailureReason
	primary := &seqLLMClient{errs: []error{rateErr}}
	fallback := &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "from fallback"}}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: primary},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 10 * time.Second},
			ExecutionConfigs: sdkruntime.ExecutionConfigs{
				LLM: sdkruntime.ExecutionConfig{MaxAttempts: 1},
			},
			NamedLLMClients: map[string]interfaces.LLMClient{"cheap": fallback},
			ErrorControl: &types.ErrorControlConfig{
				FallbackLLMClient: "cheap",
				Hooks: types.AgentErrorHooks{
					OnLLMFailure: func(_ context.Context, info types.LLMFailureInfo) types.ErrorControlDecision {
						var llmErr *interfaces.LLMError
						require.True(t, errors.As(info.Err, &llmErr))
						sawReason = llmErr.Reason
						return types.ErrorControlDecision{Action: types.ErrorControlFallbackModel}
					},
				},
			},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "hi"})
	require.NoError(t, err)
	require.Equal(t, "from fallback", result.Content)
	require.Equal(t, interfaces.LLMReasonRateLimit, sawReason)
}

// ---------------------------------------------------------------------------
// executeAgentLoop — tool execution modes
// ---------------------------------------------------------------------------

func TestExecuteAgentLoop_SequentialMode(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{
				{ToolCallID: "c1", ToolName: "t1"},
				{ToolCallID: "c2", ToolName: "t2"},
			}},
			{Content: "sequential done"},
		},
	}
	tool1 := stubTool{name: "t1", result: "r1"}
	tool2 := stubTool{name: "t2", result: "r2"}
	rt, tools := newLoopRT(t, 5, client, tool1, tool2)
	rt.ToolExecutionMode = types.AgentToolExecutionModeSequential

	result, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.Equal(t, "sequential done", result.Content)
}

func TestExecuteAgentLoop_InvalidToolMode(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "t1"}}},
		},
	}
	tool := stubTool{name: "t1", result: "r"}
	rt, tools := newLoopRT(t, 5, client, tool)
	rt.ToolExecutionMode = "invalid-mode"

	_, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid tool execution mode")
}

// ---------------------------------------------------------------------------
// executeAgentLoop — conversation
// ---------------------------------------------------------------------------

func TestExecuteAgentLoop_WithConversationID(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)

	history := []interfaces.Message{{Role: interfaces.MessageRoleUser, Content: "old message"}}
	conv.EXPECT().ListMessages(gomock.Any(), "conv-x", gomock.Any()).Return(history, nil)
	// user + assistant persisted in one batch at run end.
	conv.EXPECT().AddMessage(gomock.Any(), "conv-x", gomock.Any()).Return(nil).AnyTimes()

	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "with history"}},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:     sdkruntime.AgentLLM{Client: client},
			Session: sdkruntime.AgentSession{Conversation: conv, ConversationSize: 10},
			Limits:  sdkruntime.AgentLimits{MaxIterations: 5, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{
		UserPrompt:     "new question",
		ConversationID: "conv-x",
	})
	require.NoError(t, err)
	require.Equal(t, "with history", result.Content)
}

func TestExecuteAgentLoop_ConversationFetchErrorContinues(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)
	conv.EXPECT().ListMessages(gomock.Any(), "bad-conv", gomock.Any()).Return(nil, errors.New("store down"))
	// No AddMessage expected since conversation fetch failed (but we still try to persist).
	conv.EXPECT().AddMessage(gomock.Any(), "bad-conv", gomock.Any()).Return(nil).AnyTimes()

	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "continued without history"}},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:     sdkruntime.AgentLLM{Client: client},
			Session: sdkruntime.AgentSession{Conversation: conv},
			Limits:  sdkruntime.AgentLimits{MaxIterations: 5, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{
		UserPrompt:     "hi",
		ConversationID: "bad-conv",
	})
	// Must not fail — just warns and continues.
	require.NoError(t, err)
	require.Equal(t, "continued without history", result.Content)
}

// ---------------------------------------------------------------------------
// executeAgentLoop — retrievers
// ---------------------------------------------------------------------------

func TestExecuteAgentLoop_RetrieverPrefetch(t *testing.T) {
	ctrl := gomock.NewController(t)
	ret := ifmocks.NewMockRetriever(ctrl)
	ret.EXPECT().Name().Return("kb").AnyTimes()
	ret.EXPECT().Search(gomock.Any(), "fetch me").Return([]interfaces.Document{
		{Content: "relevant doc", Source: "kb", Score: 0.9},
	}, nil)

	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "answer with context"}},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM: sdkruntime.AgentLLM{Client: client},
			Retrievers: sdkruntime.AgentRetrievers{
				Mode:       types.RetrieverModePrefetch,
				Retrievers: []interfaces.Retriever{ret},
			},
			Limits: sdkruntime.AgentLimits{MaxIterations: 5, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "fetch me"})
	require.NoError(t, err)
	require.Equal(t, "answer with context", result.Content)
	require.Equal(t, int64(1), result.Telemetry.Storage.TotalRetrieverSearches)
	require.Equal(t, int64(0), result.Telemetry.Storage.FailedRetrieverSearches)
	require.Equal(t, int64(1), result.Telemetry.Storage.PrefetchSearches)
	require.Equal(t, int64(0), result.Telemetry.Storage.AgenticSearches)
}

func TestExecuteAgentLoop_RetrieverAllFailContinues(t *testing.T) {
	ctrl := gomock.NewController(t)
	ret := ifmocks.NewMockRetriever(ctrl)
	ret.EXPECT().Name().Return("kb").AnyTimes()
	ret.EXPECT().Search(gomock.Any(), gomock.Any()).Return(nil, errors.New("kb down"))

	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "answer without context"}},
	}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM: sdkruntime.AgentLLM{Client: client},
			Retrievers: sdkruntime.AgentRetrievers{
				Mode:       types.RetrieverModePrefetch,
				Retrievers: []interfaces.Retriever{ret},
			},
			Limits: sdkruntime.AgentLimits{MaxIterations: 5, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	result, err := runLoop(context.Background(), rt, nil, AgentLoopInput{UserPrompt: "fetch"})
	require.NoError(t, err)
	require.Equal(t, "answer without context", result.Content)
	require.Equal(t, int64(1), result.Telemetry.Storage.TotalRetrieverSearches)
	require.Equal(t, int64(1), result.Telemetry.Storage.FailedRetrieverSearches)
}

// ---------------------------------------------------------------------------
// executeAgentLoop — event emission
// ---------------------------------------------------------------------------

func TestExecuteAgentLoop_ToolEventsEmittedToChannel(t *testing.T) {
	client := &seqLLMClient{
		responses: []*interfaces.LLMResponse{
			{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "calc"}}},
			{Content: "done"},
		},
	}
	tool := stubTool{name: "calc", result: "99"}
	rt, tools := newLoopRT(t, 5, client, tool)

	ctx := context.Background()
	channel := "test-tool-events"
	eventCh, closeFn, err := rt.subscribeToAgentEvents(ctx, channel)
	require.NoError(t, err)

	// close only once
	var closeOnce sync.Once
	safeClose := func() { closeOnce.Do(func() { _ = closeFn() }) }
	defer safeClose()

	// Run the loop in a goroutine; close the subscription after it finishes so eventCh drains.
	go func() {
		_, _ = runLoop(ctx, rt, tools, AgentLoopInput{
			UserPrompt:  "compute",
			ChannelName: channel,
			EventTypes:  []events.AgentEventType{events.AgentEventAll},
		})
		safeClose()
	}()

	var collected []events.AgentEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-eventCh:
			if !ok {
				goto done
			}
			if ev != nil {
				collected = append(collected, ev)
			}
		case <-timeout:
			t.Fatal("timed out waiting for events")
		}
	}
done:
	etypes := eventTypes(collected)
	assert.Contains(t, etypes, events.AgentEventTypeToolCallStart)
	assert.Contains(t, etypes, events.AgentEventTypeToolCallEnd)
	assert.Contains(t, etypes, events.AgentEventTypeToolCallResult)
}

// ---------------------------------------------------------------------------
// executeToolsParallel
// ---------------------------------------------------------------------------

func TestExecuteToolsParallel_AllSucceed(t *testing.T) {
	t1 := stubTool{name: "t1", result: "r1"}
	t2 := stubTool{name: "t2", result: "r2"}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, t1, t2)

	calls := []base.ToolCallRequest{
		testToolCall("c1", "t1"),
		testToolCall("c2", "t2"),
	}

	msgs, err := rt.executeToolsParallel(context.Background(), loopToolsInput(tools), "msg-1", 0, calls, rt.executionPolicies(), noopEmit)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	// Order must match submission order (parallel but results are indexed).
	require.Equal(t, "r1", msgs[0].message.Content)
	require.Equal(t, "r2", msgs[1].message.Content)
}

func TestExecuteToolsParallel_ToolErrorInMessage(t *testing.T) {
	// Parallel: individual tool errors become synthetic error messages, not hard failures.
	failing := stubTool{name: "bad", execErr: errors.New("boom")}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, failing)

	calls := []base.ToolCallRequest{testToolCall("c1", "bad")}
	msgs, err := rt.executeToolsParallel(context.Background(), loopToolsInput(tools), "msg", 0, calls, rt.executionPolicies(), noopEmit)
	require.NoError(t, err) // parallel swallows into message
	require.Len(t, msgs, 1)
	require.Contains(t, msgs[0].message.Content, "boom")
	require.True(t, msgs[0].failed)
}

func TestExecuteToolsParallel_ResultsOrderPreserved(t *testing.T) {
	// Three tools; verify result order matches submission order despite concurrency.
	toolSet := []interfaces.Tool{
		stubTool{name: "a", result: "A"},
		stubTool{name: "b", result: "B"},
		stubTool{name: "c", result: "C"},
	}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, toolSet...)

	calls := []base.ToolCallRequest{
		testToolCall("1", "a"),
		testToolCall("2", "b"),
		testToolCall("3", "c"),
	}
	msgs, err := rt.executeToolsParallel(context.Background(), loopToolsInput(tools), "m", 0, calls, rt.executionPolicies(), noopEmit)
	require.NoError(t, err)
	require.Equal(t, []string{"A", "B", "C"}, []string{msgs[0].message.Content, msgs[1].message.Content, msgs[2].message.Content})
}

// ---------------------------------------------------------------------------
// executeToolsSequential
// ---------------------------------------------------------------------------

func TestExecuteToolsSequential_AllSucceed(t *testing.T) {
	t1 := stubTool{name: "s1", result: "v1"}
	t2 := stubTool{name: "s2", result: "v2"}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, t1, t2)

	calls := []base.ToolCallRequest{
		testToolCall("c1", "s1"),
		testToolCall("c2", "s2"),
	}
	msgs, err := rt.executeToolsSequential(context.Background(), loopToolsInput(tools), "msg", 0, calls, rt.executionPolicies(), noopEmit)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, "v1", msgs[0].message.Content)
	require.Equal(t, "v2", msgs[1].message.Content)
}

func TestExecuteToolsSequential_HardErrorBecomesSynthetic(t *testing.T) {
	authTool := authorizerStubLocal{name: "err-tool", allow: false, authErr: errors.New("auth backend down")}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, authTool)

	calls := []base.ToolCallRequest{testToolCall("c1", "err-tool")}
	results, err := rt.executeToolsSequential(context.Background(), loopToolsInput(tools), "msg", 0, calls, rt.executionPolicies(), noopEmit)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].failed)
	require.Contains(t, results[0].message.Content, "auth backend down")
}

// ---------------------------------------------------------------------------
// executeSingleTool
// ---------------------------------------------------------------------------

func TestExecuteSingleTool_Approved(t *testing.T) {
	tool := stubTool{name: "my-tool", result: "hello"}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	emit, evs := captureEmit()
	msg, err := rt.executeSingleTool(context.Background(), loopToolsInput(tools), "msg-1", 0, 0,
		testToolCall("c1", "my-tool"), rt.executionPolicies(), emit, nil)

	require.NoError(t, err)
	require.Equal(t, "hello", msg.message.Content)
	require.Equal(t, interfaces.MessageRoleTool, msg.message.Role)
	require.Equal(t, "my-tool", msg.message.ToolName)

	etypes := eventTypes(*evs)
	require.Contains(t, etypes, events.AgentEventTypeToolCallStart)
	require.Contains(t, etypes, events.AgentEventTypeToolCallEnd)
	require.Contains(t, etypes, events.AgentEventTypeToolCallResult)
}

func TestExecuteSingleTool_ToolExecError(t *testing.T) {
	tool := stubTool{name: "boom", execErr: errors.New("exec failed")}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	msg, err := rt.executeSingleTool(context.Background(), loopToolsInput(tools), "msg", 0, 0,
		testToolCall("c1", "boom"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err) // tool errors become a content message, not a hard error
	require.Contains(t, msg.message.Content, "exec failed")
	require.True(t, msg.failed)
}

func TestExecuteSingleTool_UnknownToolContinues(t *testing.T) {
	rt, _ := newLoopRT(t, 5, &seqLLMClient{}) // no tools registered

	msg, err := rt.executeSingleTool(context.Background(), AgentLoopInput{}, "msg", 0, 0,
		testToolCall("c1", "ghost"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err)
	require.Equal(t, base.UnknownToolMessage("ghost"), msg.message.Content)
	require.False(t, msg.failed)
	require.Equal(t, interfaces.MessageRoleTool, msg.message.Role)
	require.Equal(t, "ghost", msg.message.ToolName)
	require.Equal(t, "c1", msg.message.ToolCallID)
}

func TestExecuteSingleTool_AuthorizationDenied(t *testing.T) {
	tool := struct {
		stubTool
		allow  bool
		reason string
	}{
		stubTool: stubTool{name: "restricted"},
		allow:    false,
		reason:   "policy denied",
	}

	// Use an authorizerToolStub from the runtime_test helpers (same package).
	authTool := authorizerStubLocal{name: "restricted", allow: false, reason: "policy denied"}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, authTool)

	msg, err := rt.executeSingleTool(context.Background(), loopToolsInput(tools), "msg", 0, 0,
		testToolCall("c1", "restricted"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err)
	require.Contains(t, msg.message.Content, msgToolUnauthorized)
	require.False(t, msg.failed)
	_ = tool
}

func TestExecuteSingleTool_AuthorizationError(t *testing.T) {
	authTool := authorizerStubLocal{name: "err-tool", allow: false, authErr: errors.New("auth backend down")}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, authTool)

	_, err := rt.executeSingleTool(context.Background(), loopToolsInput(tools), "msg", 0, 0,
		testToolCall("c1", "err-tool"), rt.executionPolicies(), noopEmit, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "auth backend down")
}

func TestExecuteSingleTool_ApprovalUnavailable(t *testing.T) {
	// No channel, no handler → approval status = unavailable, tool not run.
	tool := stubTool{name: "guarded", result: "secret", needsApproval: true}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	msg, err := rt.executeSingleTool(context.Background(),
		AgentLoopInput{ChannelName: "", ApprovalHandler: nil, Tools: tools}, "msg", 0, 0,
		testToolCallNeedsApproval("c1", "guarded"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err)
	require.Contains(t, msg.message.Content, msgToolApprovalUnavailable)
}

func TestExecuteSingleTool_ApprovalHandlerApproves(t *testing.T) {
	tool := stubTool{name: "guarded", result: "ok", needsApproval: true}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	handler := func(_ context.Context, req *types.ApprovalRequest) {
		_ = req.Respond(types.ApprovalStatusApproved)
	}

	msg, err := rt.executeSingleTool(context.Background(),
		AgentLoopInput{ApprovalHandler: handler, Tools: tools}, "msg", 0, 0,
		testToolCallNeedsApproval("c1", "guarded"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err)
	require.Equal(t, "ok", msg.message.Content)
}

func TestExecuteSingleTool_ApprovalHandlerRejects(t *testing.T) {
	tool := stubTool{name: "guarded", result: "secret", needsApproval: true}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	handler := func(_ context.Context, req *types.ApprovalRequest) {
		_ = req.Respond(types.ApprovalStatusRejected)
	}

	msg, err := rt.executeSingleTool(context.Background(),
		AgentLoopInput{ApprovalHandler: handler, Tools: tools}, "msg", 0, 0,
		testToolCallNeedsApproval("c1", "guarded"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err)
	require.Equal(t, msgToolRejected, msg.message.Content)
}

func TestExecuteSingleTool_StreamingApproveUnblocks(t *testing.T) {
	// Streaming path: ChannelName set, no ApprovalHandler.
	// We call rt.approve from a goroutine to unblock executeSingleTool.
	tool := stubTool{name: "guarded", result: "stream-ok", needsApproval: true}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	// Capture the approval token from the emitted CUSTOM event.
	var capturedToken string
	var mu sync.Mutex
	tokenSet := make(chan struct{})

	emit := func(ev events.AgentEvent) {
		if ev == nil || ev.Type() != events.AgentEventTypeCustom {
			return
		}
		customEv, ok := ev.(*events.AgentCustomEvent)
		if !ok {
			return
		}
		val, err := events.ParseCustomEventApproval(customEv)
		if err != nil || val.ApprovalToken == "" {
			return
		}
		mu.Lock()
		capturedToken = val.ApprovalToken
		mu.Unlock()
		select {
		case <-tokenSet:
		default:
			close(tokenSet)
		}
	}

	done := make(chan struct{})
	var (
		result    toolResult
		resultErr error
	)
	go func() {
		defer close(done)
		result, resultErr = rt.executeSingleTool(
			context.Background(),
			AgentLoopInput{ChannelName: "some-channel", Tools: tools}, // streaming path
			"msg", 0, 0,
			testToolCallNeedsApproval("c1", "guarded"),
			rt.executionPolicies(),
			emit,
			nil,
		)
	}()

	// Wait for the token, then approve.
	select {
	case <-tokenSet:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for approval token")
	}
	mu.Lock()
	tok := capturedToken
	mu.Unlock()

	require.NoError(t, rt.approve(context.Background(), tok, types.ApprovalStatusApproved))

	<-done
	require.NoError(t, resultErr)
	require.Equal(t, "stream-ok", result.message.Content)
}

func TestExecuteSingleTool_ApprovalTimeout(t *testing.T) {
	tool := stubTool{name: "guarded", result: "should not run", needsApproval: true}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentSpec(sdkruntime.AgentSpec{Name: "loop-agent", SystemPrompt: "sys"}),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:    sdkruntime.AgentLLM{Client: &seqLLMClient{}},
			Limits: sdkruntime.AgentLimits{MaxIterations: 5, Timeout: 10 * time.Second, ApprovalTimeout: 30 * time.Millisecond},
		}),
	)
	require.NoError(t, err)
	tools := []interfaces.Tool{tool}

	msg, err := rt.executeSingleTool(context.Background(),
		AgentLoopInput{ChannelName: "some-channel", Tools: tools}, "msg", 0, 0,
		testToolCallNeedsApproval("c1", "guarded"), rt.executionPolicies(), noopEmit, nil)
	require.NoError(t, err)
	require.Equal(t, msgToolApprovalTimedOut, msg.message.Content)
	require.False(t, msg.failed)
}

func TestExecuteSingleTool_ApprovalContextCancel(t *testing.T) {
	tool := stubTool{name: "guarded", result: "should not run", needsApproval: true}
	rt, tools := newLoopRT(t, 5, &seqLLMClient{}, tool)

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err := rt.executeSingleTool(ctx,
		AgentLoopInput{ChannelName: "some-channel", Tools: tools}, "msg", 0, 0,
		testToolCallNeedsApproval("c1", "guarded"), rt.executionPolicies(), noopEmit, nil)

	<-done
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
}

// ---------------------------------------------------------------------------
// publishEventToChannel
// ---------------------------------------------------------------------------

func TestPublishEventToChannel_NoOpWhenChannelEmpty(t *testing.T) {
	rt, _ := newLoopRT(t, 5, &seqLLMClient{})
	require.NotPanics(t, func() {
		rt.publishEventToChannel(context.Background(), "", events.NewAgentRunErrorEvent("x"))
	})
}

func TestPublishEventToChannel_NoOpWhenNilEvent(t *testing.T) {
	rt, _ := newLoopRT(t, 5, &seqLLMClient{})
	require.NotPanics(t, func() {
		rt.publishEventToChannel(context.Background(), "ch", nil)
	})
}

func TestPublishEventToChannel_NoOpWhenNilEventbus(t *testing.T) {
	rt := &LocalRuntime{
		Runtime: base.Runtime{
			AgentSpec: sdkruntime.AgentSpec{Name: "a"},
		},
		logger: logger.NoopLogger(),
		// eventbus is nil
	}
	require.NotPanics(t, func() {
		rt.publishEventToChannel(context.Background(), "ch", events.NewAgentRunErrorEvent("x"))
	})
}

// ---------------------------------------------------------------------------
// persistConversationMessages
// ---------------------------------------------------------------------------

func TestPersistConversationMessages_NilConversation(t *testing.T) {
	rt, _ := newLoopRT(t, 5, &seqLLMClient{})
	rt.persistConversationMessages(context.Background(), "c", []interfaces.Message{
		{Role: interfaces.MessageRoleUser, Content: "hi"},
	})
}

func TestPersistConversationMessages_StoresAllMessages(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)
	conv.EXPECT().AddMessage(gomock.Any(), "conv-1", gomock.Any()).Return(nil).Times(3)

	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:     sdkruntime.AgentLLM{Client: &seqLLMClient{}},
			Session: sdkruntime.AgentSession{Conversation: conv},
			Limits:  sdkruntime.AgentLimits{Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	msgs := []interfaces.Message{
		{Role: interfaces.MessageRoleUser, Content: "1"},
		{Role: interfaces.MessageRoleAssistant, Content: "2"},
		{Role: interfaces.MessageRoleTool, Content: "3"},
	}
	rt.persistConversationMessages(context.Background(), "conv-1", msgs)
}

func TestPersistConversationMessages_AddMessageErrorContinues(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)
	conv.EXPECT().AddMessage(gomock.Any(), "c", gomock.Any()).Return(errors.New("store err"))

	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:     sdkruntime.AgentLLM{Client: &seqLLMClient{}},
			Session: sdkruntime.AgentSession{Conversation: conv},
			Limits:  sdkruntime.AgentLimits{Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	rt.persistConversationMessages(context.Background(), "c", []interfaces.Message{
		{Role: interfaces.MessageRoleUser, Content: "hi"},
	})
}

func TestPersistConversationMessages_ContinuesAfterFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)
	gomock.InOrder(
		conv.EXPECT().AddMessage(gomock.Any(), "c", gomock.Any()).Return(errors.New("first fail")),
		conv.EXPECT().AddMessage(gomock.Any(), "c", gomock.Any()).Return(nil),
	)

	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:     sdkruntime.AgentLLM{Client: &seqLLMClient{}},
			Session: sdkruntime.AgentSession{Conversation: conv},
			Limits:  sdkruntime.AgentLimits{Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)

	rt.persistConversationMessages(context.Background(), "c", []interfaces.Message{
		{Role: interfaces.MessageRoleUser, Content: "1"},
		{Role: interfaces.MessageRoleAssistant, Content: "2"},
	})
}

// ---------------------------------------------------------------------------
// executeWithPolicy — timeout and retry budget
// ---------------------------------------------------------------------------

func TestRunStep_success(t *testing.T) {
	t.Parallel()
	got, err := executeWithPolicy(context.Background(), sdkruntime.ExecutionConfig{Timeout: time.Second, MaxAttempts: 1}.ToPolicy(),
		func(ctx context.Context) (string, error) {
			return "ok", nil
		})
	require.NoError(t, err)
	require.Equal(t, "ok", got)
}

func TestRunStep_retriesThenSucceeds(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	got, err := executeWithPolicy(context.Background(), sdkruntime.ExecutionConfig{Timeout: time.Second, MaxAttempts: 3}.ToPolicy(),
		func(ctx context.Context) (int, error) {
			if calls.Add(1) < 3 {
				return 0, errors.New("transient")
			}
			return 42, nil
		})
	require.NoError(t, err)
	require.Equal(t, 42, got)
	require.Equal(t, int32(3), calls.Load())
}

func TestRunStep_exhaustsRetries(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	_, err := executeWithPolicy(context.Background(), sdkruntime.ExecutionConfig{Timeout: time.Second, MaxAttempts: 2}.ToPolicy(),
		func(ctx context.Context) (struct{}, error) {
			calls.Add(1)
			return struct{}{}, errors.New("fail")
		})
	require.Error(t, err)
	require.Equal(t, int32(2), calls.Load())
}

func TestRunStep_respectsParentCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := executeWithPolicy(ctx, sdkruntime.ExecutionConfig{Timeout: time.Second, MaxAttempts: 3}.ToPolicy(),
		func(ctx context.Context) (struct{}, error) {
			return struct{}{}, errors.New("fail")
		})
	require.ErrorIs(t, err, context.Canceled)
}

func TestRunStep_perAttemptTimeout(t *testing.T) {
	t.Parallel()
	start := time.Now()
	_, err := executeWithPolicy(context.Background(), sdkruntime.ExecutionConfig{Timeout: 20 * time.Millisecond, MaxAttempts: 1}.ToPolicy(),
		func(ctx context.Context) (struct{}, error) {
			<-ctx.Done()
			return struct{}{}, ctx.Err()
		})
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
}

func TestSubAgentExecutionPolicy_timeoutFallback(t *testing.T) {
	// No override and no run timeout: SubAgent.Timeout stays zero (SDK default has no timeout).
	rt := &LocalRuntime{}
	require.Equal(t, time.Duration(0), rt.subAgentExecutionPolicy().Timeout)

	// No override but run timeout set: falls back to run timeout.
	rt.AgentConfig.Limits.Timeout = 60 * time.Minute
	require.Equal(t, 60*time.Minute, rt.subAgentExecutionPolicy().Timeout)

	// Explicit agent override wins over run timeout.
	rt.AgentConfig.ExecutionConfigs.SubAgent = sdkruntime.ExecutionConfig{Timeout: 20 * time.Minute}
	require.Equal(t, 20*time.Minute, rt.subAgentExecutionPolicy().Timeout)
}

func TestApprovalTaskTimeout_defaultsAndCaps(t *testing.T) {
	rt := &LocalRuntime{}
	rt.AgentConfig.Limits.ApprovalTimeout = 0
	require.Equal(t, types.MaxApprovalTimeout, rt.approvalTaskTimeout())

	rt.AgentConfig.Limits.ApprovalTimeout = 2 * time.Minute
	require.Equal(t, 2*time.Minute, rt.approvalTaskTimeout())

	rt.AgentConfig.Limits.ApprovalTimeout = types.MaxApprovalTimeout + time.Hour
	require.Equal(t, types.MaxApprovalTimeout, rt.approvalTaskTimeout())
}

// ---------------------------------------------------------------------------
// authorizerStubLocal — tool with configurable authorization for loop tests
// ---------------------------------------------------------------------------

type authorizerStubLocal struct {
	name    string
	allow   bool
	reason  string
	authErr error
}

func (a authorizerStubLocal) Name() string                      { return a.name }
func (a authorizerStubLocal) DisplayName() string               { return a.name }
func (a authorizerStubLocal) Description() string               { return "" }
func (a authorizerStubLocal) Parameters() interfaces.JSONSchema { return nil }
func (a authorizerStubLocal) Execute(_ context.Context, _ map[string]any) (any, error) {
	return "auth-result", nil
}
func (a authorizerStubLocal) Authorize(_ context.Context, _ map[string]any) (interfaces.ToolAuthorizationDecision, error) {
	return interfaces.ToolAuthorizationDecision{Allow: a.allow, Reason: a.reason}, a.authErr
}

func TestExecuteAgentLoop_InputModifyReachesDownstream(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)
	conv.EXPECT().ListMessages(gomock.Any(), "conv", gomock.Any()).Return(nil, nil)
	var saved []interfaces.Message
	conv.EXPECT().AddMessage(gomock.Any(), "conv", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, msg interfaces.Message) error {
			saved = append(saved, msg)
			return nil
		},
	).AnyTimes()

	ret := ifmocks.NewMockRetriever(ctrl)
	ret.EXPECT().Name().Return("kb").AnyTimes()
	ret.EXPECT().Search(gomock.Any(), "redacted question").Return(nil, nil)

	mem := &queryMemory{}
	memCfg := memory.DefaultConfig(mem)
	redact, err := guardrail.RegexRedact("pii", "secret", "redacted", guardrail.StageInput)
	require.NoError(t, err)
	client := &captureReqLLM{seqLLMClient: seqLLMClient{
		responses: []*interfaces.LLMResponse{{Content: "ok"}},
	}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:        sdkruntime.AgentLLM{Client: client},
			Session:    sdkruntime.AgentSession{Conversation: conv},
			Memory:     sdkruntime.AgentMemory{Config: &memCfg},
			Retrievers: sdkruntime.AgentRetrievers{Mode: types.RetrieverModePrefetch, Retrievers: []interfaces.Retriever{ret}},
			Guardrails: []guardrail.Guardrail{redact},
			Limits:     sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)
	_, err = rt.executeAgentLoop(context.Background(), AgentLoopInput{
		UserPrompt:     "secret question",
		ConversationID: "conv",
		MemoryScope:    interfaces.MemoryScope{UserID: "u"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, client.reqs)
	require.Contains(t, messageText(client.reqs[0].Messages), "redacted question")
	require.NotContains(t, messageText(client.reqs[0].Messages), "secret")
	require.Equal(t, []string{"redacted question"}, mem.queries)
	var user string
	for _, msg := range saved {
		if msg.Role == interfaces.MessageRoleUser {
			user = msg.Content
		}
	}
	require.Equal(t, "redacted question", user)
}

func TestExecuteAgentLoop_InputDenyPersistsNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	conv := ifmocks.NewMockConversation(ctrl)
	deny, err := guardrail.RegexDeny("pii", "secret", "no", guardrail.StageInput)
	require.NoError(t, err)
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "ok"}}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:        sdkruntime.AgentLLM{Client: client},
			Session:    sdkruntime.AgentSession{Conversation: conv},
			Guardrails: []guardrail.Guardrail{deny},
			Limits:     sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)
	_, err = rt.executeAgentLoop(context.Background(), AgentLoopInput{
		UserPrompt:     "secret",
		ConversationID: "conv",
	})
	require.ErrorIs(t, err, types.ErrGuardrailBlocked)
	require.Equal(t, 0, client.call)
}

func TestExecuteAgentLoop_OutputDenySkipsLLMFailure(t *testing.T) {
	var failures int
	deny, err := guardrail.RegexDeny("out", "bad", "no", guardrail.StageOutput)
	require.NoError(t, err)
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "bad answer"}}}
	rt, err := NewLocalRuntime(
		testNoDurability(),
		WithLogger(logger.NoopLogger()),
		WithAgentConfig(sdkruntime.AgentConfig{
			LLM:        sdkruntime.AgentLLM{Client: client},
			Guardrails: []guardrail.Guardrail{deny},
			ErrorControl: &types.ErrorControlConfig{Hooks: types.AgentErrorHooks{
				OnLLMFailure: func(context.Context, types.LLMFailureInfo) types.ErrorControlDecision {
					failures++
					return types.ErrorControlDecision{}
				},
			}},
			Limits: sdkruntime.AgentLimits{MaxIterations: 3, Timeout: 5 * time.Second},
		}),
	)
	require.NoError(t, err)
	_, err = rt.executeAgentLoop(context.Background(), AgentLoopInput{UserPrompt: "hi"})
	require.ErrorIs(t, err, types.ErrGuardrailBlocked)
	require.Equal(t, 1, client.call)
	require.Equal(t, 0, failures)
}

func TestExecuteAgentLoop_InputGuardrailOnceAcrossToolRounds(t *testing.T) {
	var n int
	g := guardrail.New("once", func(_ context.Context, in guardrail.Input) (guardrail.Decision, error) {
		if in.Stage == guardrail.StageInput {
			n++
		}
		return guardrail.Allow(), nil
	}, guardrail.StageInput)
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "echo", Args: map[string]any{}}}},
		{Content: "done"},
	}}
	rt, tools := newLoopRT(t, 4, client, stubTool{name: "echo", result: "ok"})
	rt.AgentConfig.Guardrails = []guardrail.Guardrail{g}
	_, err := runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "go"})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 2, client.call)
}

func TestExecuteAgentLoop_BeforeLLMSeesRedactedPrompt(t *testing.T) {
	redact, err := guardrail.RegexRedact("pii", "secret", "redacted", guardrail.StageInput)
	require.NoError(t, err)
	var seen []string
	client := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{ToolCallID: "c1", ToolName: "echo", Args: map[string]any{}}}},
		{Content: "done"},
	}}
	rt, tools := newLoopRT(t, 4, client, stubTool{name: "echo", result: "ok"})
	rt.AgentConfig.Guardrails = []guardrail.Guardrail{redact}
	rt.AgentConfig.Hooks = []hooks.HookGroup{{
		Name: "see",
		Hooks: hooks.AgentHooks{BeforeLLM: []hooks.BeforeLLMHook{
			func(_ context.Context, in hooks.BeforeLLMHookInput) (hooks.BeforeLLMHookOutput, error) {
				seen = append(seen, messageText(in.Request.Messages))
				return hooks.BeforeLLMHookOutput{Request: in.Request}, nil
			},
		}},
	}}
	_, err = runLoop(context.Background(), rt, tools, AgentLoopInput{UserPrompt: "secret please"})
	require.NoError(t, err)
	require.Len(t, seen, 2)
	for _, text := range seen {
		require.Contains(t, text, "redacted please")
		require.NotContains(t, text, "secret")
	}
}

func TestExecuteAgentLoop_SubAgentGuardrailSeesDelegatedQuery(t *testing.T) {
	var seen []string
	child := guardrail.New("child", func(_ context.Context, in guardrail.Input) (guardrail.Decision, error) {
		seen = append(seen, in.Text)
		return guardrail.Allow(), nil
	}, guardrail.StageInput)
	childClient := &seqLLMClient{responses: []*interfaces.LLMResponse{{Content: "child done"}}}
	childRT, _ := newLoopRT(t, 2, childClient)
	childRT.AgentConfig.Guardrails = []guardrail.Guardrail{child}

	parentClient := &seqLLMClient{responses: []*interfaces.LLMResponse{
		{ToolCalls: []*interfaces.ToolCall{{
			ToolCallID: "c1",
			ToolName:   "research",
			Args:       map[string]any{"query": "delegated question"},
		}}},
		{Content: "parent done"},
	}}
	parentRT, _ := newLoopRT(t, 3, parentClient, stubTool{name: "research", result: "unused"})
	_, err := parentRT.executeAgentLoop(context.Background(), AgentLoopInput{
		UserPrompt:       "parent prompt",
		Tools:            []interfaces.Tool{stubTool{name: "research", result: "unused"}},
		MaxSubAgentDepth: 2,
		SubAgentRoutes: map[string]subAgentRoute{
			"research": {name: "researcher", runtime: childRT},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"delegated question"}, seen)
}

type captureReqLLM struct {
	seqLLMClient
	reqs []*interfaces.LLMRequest
}

func (c *captureReqLLM) Generate(ctx context.Context, req *interfaces.LLMRequest) (*interfaces.LLMResponse, error) {
	if req != nil {
		cp := *req
		c.reqs = append(c.reqs, &cp)
	}
	return c.seqLLMClient.Generate(ctx, req)
}

func messageText(msgs []interfaces.Message) string {
	var b strings.Builder
	for _, msg := range msgs {
		b.WriteString(msg.Content)
		b.WriteByte('\n')
	}
	return b.String()
}

type queryMemory struct {
	queries []string
}

func (m *queryMemory) Store(context.Context, interfaces.MemoryScope, interfaces.MemoryRecord, ...interfaces.StoreMemoryOption) (string, error) {
	return "id", nil
}

func (m *queryMemory) Load(_ context.Context, _ interfaces.MemoryScope, query string, _ ...interfaces.LoadMemoryOption) ([]interfaces.MemoryEntry, error) {
	if query != "" {
		m.queries = append(m.queries, query)
		return []interfaces.MemoryEntry{{ID: "1", Text: "remembered"}}, nil
	}
	return nil, nil
}

func (m *queryMemory) Clear(context.Context, interfaces.MemoryScope) error { return nil }
