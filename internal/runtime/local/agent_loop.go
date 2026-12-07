package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agenticenv/agent-sdk-go/internal/eventbus"
	"github.com/agenticenv/agent-sdk-go/internal/events"
	"github.com/agenticenv/agent-sdk-go/internal/hooks"
	sdkruntime "github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/runtime/base"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/guardrail"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
	"github.com/agenticenv/agent-sdk-go/pkg/logger"
	durable "github.com/agenticenv/durable-go"
	"github.com/google/uuid"
)

const (
	msgToolRejected            = "Tool execution was rejected by the user."
	msgToolApprovalUnavailable = "Tool approval could not be completed because no approval handler is configured; continuing without running the tool."
	msgToolUnauthorized        = "Tool execution was denied by authorization policy."
	msgToolApprovalTimedOut    = "Tool approval timed out; continuing without running the tool."
)

// AgentLoopInput holds per-run execution inputs for one local agent run.
// Mirrors AgentWorkflowInput (Temporal) for in-process execution — same fields, same semantics.
// Static agent wiring lives on the runtime [base.Runtime.AgentConfig]; resolved tools are per-run on Tools.
type AgentLoopInput struct {
	UserPrompt       string
	ConversationID   string
	StreamingEnabled bool
	// Tools is the resolved tool list for this run.
	Tools []interfaces.Tool
	// ChannelName is the eventbus channel events are published to during this run.
	// Sub-agents receive the parent's ChannelName so their events go directly to the parent stream.
	// Empty = no event fanout.
	ChannelName string
	// EventTypes filters which events are published to ChannelName (same semantics as Temporal).
	// Empty = publish nothing; ["*"] = all types; a specific list = only those types.
	EventTypes []events.AgentEventType
	// ApprovalHandler is called when a tool requires human approval. May be nil (approval → unavailable).
	ApprovalHandler types.ApprovalHandler
	// SubAgentRoutes maps sub-agent tool name → local route. Built by the local runtime from
	// ExecuteRequest.SubAgents before executeAgentLoop is called. Mirrors AgentWorkflowInput.SubAgentRoutes.
	SubAgentRoutes map[string]subAgentRoute
	// SubAgentDepth is the current nesting depth (0 = top-level, 1 = direct sub-agent, etc.).
	SubAgentDepth int
	// MaxSubAgentDepth caps recursive delegation. Mirrors AgentWorkflowInput.MaxSubAgentDepth.
	MaxSubAgentDepth int
	// MemoryScope is resolved before the run and used for recall/store.
	MemoryScope interfaces.MemoryScope
	// RunID is the stable identifier for this agent run; passed to LLM hooks via [RunMeta].
	RunID string
	// BudgetTracker tracks per-run token and cost usage against the configured limits.
	// Nil when no budget is configured. Shared with nested subagent calls; subagent calls
	// set EnforceBudget=false so only the root run triggers OnExceeded.
	BudgetTracker *base.BudgetTracker
	// EnforceBudget controls whether the budget check runs after each LLM call.
	// True on root runs when WithBudget is configured; false on nested subagent calls
	// so the parent run's tracker accumulates child usage and enforces the limit.
	EnforceBudget bool

	// --- durable-go wiring. Both fields are the zero value (nil, "") on the
	// non-durable path and on sub-agent recursion when the parent itself is not durable;
	// executeAgentLoop and its helpers fall back to the original in-memory behavior
	// whenever stepRunner is nil. See durable_engine.go and the runStep helper below. ---

	// stepRunner is the durable-go StepRunner for this run, or nil when durability is
	// disabled. Shared unchanged across nested sub-agent executeAgentLoop calls — a
	// sub-agent has no durable.Task of its own; its LLM/tool calls are steps on the same
	// parent run, disambiguated by stepPrefix.
	stepRunner *durable.StepRunner
	// stepPrefix is prepended to every step ID this call generates (empty at the top
	// level). A sub-agent delegation extends it so nested step IDs cannot collide with
	// the parent's or a sibling delegation's: see the "subagent-<iter>-<idx>/" prefix
	// built in executeSingleTool.
	stepPrefix string
	// circuitBreaker is the per-run same-args / A-B-A-B tracker. Shared with nested sub-agent
	// loops. Nil when WithErrorControl has no CircuitBreaker.
	circuitBreaker *base.CircuitBreaker
	// circuitNow is the runtime-safe clock for this iteration (durable step / time.Now).
	circuitNow time.Time

	// budgetApprovalSeq disambiguates budget-approval step IDs across an entire run tree
	// (including sub-agents, which share one BudgetTracker). A plain iteration/phase key
	// is not always unique — a tight budget can breach more than once without the
	// iteration counter advancing in between. Nil on the non-durable path. Shared by
	// pointer so every recursion level draws from the same sequence.
	budgetApprovalSeq *atomic.Int64

	// LLMClient is a WithNamedLLMClients name for this run. Empty leaves selection to the
	// agent's selector, or the primary client when no selector is set. Not copied to sub-agents.
	LLMClient string

	// eventBus is the bus for this run. Nil uses the runtime's own bus.
	// A parent sets its bus so nested sub-agents publish on the parent stream
	// without mutating the shared sub-agent runtime.
	eventBus eventbus.EventBus

	// Action is the caller and delegation context. Empty when the agent has no action policy.
	Action base.ActionRunContext
	// actionLedger is set by executeAgentLoop when a policy is configured.
	actionLedger *actionLedger
}

// runStep wraps fn as a durable-go step when sr is non-nil, memoising fn's result under
// stepID (empty struct input — call sites close over their args) and replaying it
// (without re-invoking fn) on a later resume; when sr is nil it just calls fn directly
// (opts are ignored), so every call site works unchanged on the non-durable path.
func runStep[O any](ctx context.Context, sr *durable.StepRunner, stepID string, fn func(context.Context) (O, error), opts ...durable.StepOption) (O, error) {
	if sr == nil {
		return fn(ctx)
	}
	return durable.RunStep(ctx, sr, stepID, struct{}{}, func(ctx context.Context, _ struct{}) (O, error) {
		return fn(ctx)
	}, opts...).Get(ctx)
}

// nextBudgetApprovalStepID returns a fresh, run-tree-unique step ID for one budget
// approval pause, or "" when seq is nil (non-durable path — caller must not call
// durable.RunStep with an empty ID; the "" sentinel tells awaitBudgetApprovalStatus to
// skip the durable wrapper entirely).
func nextBudgetApprovalStepID(prefix string, seq *atomic.Int64) string {
	if seq == nil {
		return ""
	}
	return fmt.Sprintf("%sbudget-approval-%d", prefix, seq.Add(1))
}

// AgentLoopResult is the outcome of a completed local agent run.
type AgentLoopResult struct {
	Content   string
	LLMUsage  *interfaces.LLMUsage
	Telemetry *types.AgentTelemetry
	Actions   *types.ActionSummary
}

type toolResult struct {
	message    interfaces.Message
	failed     bool // true: hard err, ExecuteTool err, or ctx cancel
	completion base.ActionCompletion
}

// publishEventToChannel marshals ev and publishes it on channelName via the runtime eventbus.
// A nil eventbus, empty channel, or nil event is a no-op.
func (rt *LocalRuntime) publishEventToChannel(ctx context.Context, channelName string, ev events.AgentEvent) {
	rt.publishOnBus(ctx, rt.eventbus, channelName, ev)
}

// publishInputEvent publishes ev on this run's bus. A parent bus passed on input
// is used as-is so a shared sub-agent runtime is not retargeted.
func (rt *LocalRuntime) publishInputEvent(ctx context.Context, input AgentLoopInput, ev events.AgentEvent) {
	bus := input.eventBus
	if bus == nil {
		bus = rt.eventbus
	}
	rt.publishOnBus(ctx, bus, input.ChannelName, ev)
}

func (rt *LocalRuntime) publishOnBus(ctx context.Context, bus eventbus.EventBus, channelName string, ev events.AgentEvent) {
	if ev == nil || strings.TrimSpace(channelName) == "" || bus == nil {
		return
	}
	data, err := json.Marshal(ev)
	if err != nil {
		rt.logger.Warn(ctx, "local: failed to marshal agent event",
			slog.String("scope", "loop"),
			slog.Any("error", err))
		return
	}
	if err := bus.Publish(ctx, channelName, data); err != nil {
		rt.logger.Warn(ctx, "local: failed to publish agent event",
			slog.String("scope", "loop"),
			slog.String("channel", channelName),
			slog.Any("error", err))
	}
}

// executeAgentLoop executes the full agent loop in-process using base.Runtime core methods.
// It mirrors the orchestration logic of AgentWorkflow but calls base methods directly
// instead of dispatching to Temporal activities.
// Events are published on input.eventBus (the runtime bus when that is unset) to input.ChannelName.
func (rt *LocalRuntime) executeAgentLoop(ctx context.Context, input AgentLoopInput) (*AgentLoopResult, error) {
	if input.eventBus == nil {
		input.eventBus = rt.eventbus
	}
	log := rt.logger
	telemetry := base.NewAgentTelemetry(time.Now())
	agentName := rt.AgentSpec.Name
	model := rt.AgentConfig.LLM.Client.GetModel()

	ctx, span := rt.Tracer.StartSpan(ctx, "agent.loop",
		interfaces.Attribute{Key: "agent.name", Value: agentName},
		interfaces.Attribute{Key: "model", Value: model},
	)
	defer span.End()

	tools := input.Tools
	policies := rt.executionPolicies()
	if rt.HasGuardrails(guardrail.StageInput) {
		text, err := runStep(ctx, input.stepRunner, input.stepPrefix+"guardrail-input", func(stepCtx context.Context) (string, error) {
			return executeWithPolicy(stepCtx, policies.Guardrail, func(attemptCtx context.Context) (string, error) {
				return rt.ApplyInputGuardrails(attemptCtx, base.ApplyInputGuardrailsInput{
					Logger:    log,
					AgentName: agentName,
					RunID:     input.RunID,
					Text:      input.UserPrompt,
				})
			})
		})
		if err != nil {
			return nil, err
		}
		input.UserPrompt = text
	}
	if err := rt.loadActionLedger(ctx, &input); err != nil {
		return nil, err
	}

	maxIter := base.EffectiveMaxIterations(rt.AgentConfig.Limits.MaxIterations)
	originalMaxIter := maxIter
	useFallback := false
	sel := base.NewLLMCallSelection(input.LLMClient)
	trackClients := base.LLMSelectionActive(input.LLMClient, rt.AgentConfig.LLMSelector)
	iterationsExtended := false
	if input.circuitBreaker == nil {
		input.circuitBreaker = base.NewCircuitBreaker(rt.AgentConfig.ErrorControl)
	}

	toolExecMode := rt.ToolExecutionMode
	if toolExecMode == "" {
		toolExecMode = types.AgentToolExecutionModeParallel
	}

	// Warn when a budget is configured on a sub-agent run — the parent's budget applies and
	// this agent's budget will not be enforced for this invocation.
	if input.BudgetTracker != nil && !input.EnforceBudget && input.SubAgentDepth > 0 {
		log.Warn(ctx, "local: agent has WithBudget but is running as a sub-agent; "+
			"budget enforcement is disabled for this invocation — the parent run's budget applies",
			slog.String("scope", "loop"),
			slog.Int("sub_agent_depth", input.SubAgentDepth))
	}

	// Internal emit: publish events to the eventbus channel for this run.
	// EventTypes acts as a publish filter: empty = no events; ["*"] = all; otherwise only listed types.
	emit := func(ev events.AgentEvent) {
		if ev == nil || len(input.EventTypes) == 0 {
			return
		}
		allowed := false
		for _, et := range input.EventTypes {
			if et == events.AgentEventAll || et == ev.Type() {
				allowed = true
				break
			}
		}
		if !allowed {
			return
		}
		rt.publishInputEvent(ctx, input, ev)
	}

	// Build initial message list from user prompt.
	messages := []interfaces.Message{
		{Role: interfaces.MessageRoleUser, Content: input.UserPrompt},
	}

	// Prepend conversation history when conversation memory is configured for this run.
	persistedMessageCount := 0
	if rt.conversationMemoryEnabled(input) {
		convMsgs, err := runStep(ctx, input.stepRunner, input.stepPrefix+"conversation-fetch", func(stepCtx context.Context) ([]interfaces.Message, error) {
			return rt.FetchConversationMessages(stepCtx, log, input.ConversationID)
		})
		if err != nil {
			log.Warn(ctx, "local: failed to load conversation history, continuing without it",
				slog.String("scope", "loop"),
				slog.String("conversationID", input.ConversationID),
				slog.Any("error", err))
		} else {
			input.Action.Turns = rt.ActionTurns(convMsgs)
			messages = append(convMsgs, messages...)
			persistedMessageCount = len(convMsgs)
		}
	}

	// Pre-fetch long-term memory context when recall is enabled.
	memoryContext := ""
	if rt.MemoryConfigured() && rt.RecallEnabled() {
		log.Debug(ctx, "local: memory recall started", slog.String("scope", "loop"))
		res, err := runStep(ctx, input.stepRunner, input.stepPrefix+"memory-recall", func(stepCtx context.Context) (*base.MemoryResult, error) {
			return executeWithPolicy(stepCtx, policies.Memory, func(attemptCtx context.Context) (*base.MemoryResult, error) {
				return rt.ExecuteMemoryRecall(attemptCtx, base.ExecuteMemoryRecallInput{
					Logger:    log,
					RunID:     input.RunID,
					Iteration: 0,
					Scope:     input.MemoryScope,
					Query:     input.UserPrompt,
				})
			})
		})
		if err != nil {
			return nil, fmt.Errorf("memory recall: %w", err)
		}
		memoryContext = res.Context
		telemetry.Storage.TotalMemoryRecalls += res.TotalRecalls
		telemetry.Storage.FailedMemoryRecalls += res.FailedRecalls
		log.Debug(ctx, "local: memory recall done",
			slog.String("scope", "loop"),
			slog.Bool("hasContext", memoryContext != ""))
	}

	// Pre-fetch retriever context for prefetch/hybrid modes.
	retrieverContext := ""
	retrieverMode := rt.AgentConfig.Retrievers.Mode
	if (retrieverMode == types.RetrieverModePrefetch || retrieverMode == types.RetrieverModeHybrid) &&
		len(rt.AgentConfig.Retrievers.Retrievers) > 0 {
		log.Debug(ctx, "local: retriever prefetch started",
			slog.String("scope", "loop"),
			slog.String("mode", string(retrieverMode)),
			slog.Int("retrieverCount", len(rt.AgentConfig.Retrievers.Retrievers)))
		res, err := runStep(ctx, input.stepRunner, input.stepPrefix+"retriever-prefetch", func(stepCtx context.Context) (*base.RetrieverResult, error) {
			return executeWithPolicy(stepCtx, policies.Retriever, func(attemptCtx context.Context) (*base.RetrieverResult, error) {
				return rt.ExecuteRetrievers(attemptCtx, base.ExecuteRetrieversInput{
					Logger:    log,
					RunID:     input.RunID,
					Iteration: 0,
					Query:     input.UserPrompt,
				})
			})
		})
		if err != nil {
			return nil, fmt.Errorf("retriever prefetch: %w", err)
		}
		retrieverContext = res.Context
		telemetry.Storage.TotalRetrieverSearches += res.TotalSearches
		telemetry.Storage.FailedRetrieverSearches += res.FailedSearches
		telemetry.Storage.PrefetchSearches += res.TotalSearches
		log.Debug(ctx, "local: retriever prefetch done",
			slog.String("scope", "loop"),
			slog.Bool("hasContext", retrieverContext != ""))
	}

	var lastContent string
	var llmUsage *interfaces.LLMUsage

	for iter := 0; iter < maxIter; iter++ {
		if input.circuitBreaker != nil {
			now, nowErr := runStep(ctx, input.stepRunner, fmt.Sprintf("%scb-now-%d", input.stepPrefix, iter),
				func(context.Context) (time.Time, error) { return time.Now(), nil })
			if nowErr != nil {
				return nil, nowErr
			}
			input.circuitNow = now
		}
		messageID := uuid.New().String()
		log.Debug(ctx, "local: LLM call started",
			slog.String("scope", "loop"),
			slog.Int("iteration", iter),
			slog.Int("messageCount", len(messages)))

		executeLLMInput := base.ExecuteLLMInput{
			Logger:           log,
			AgentName:        agentName,
			MessageID:        messageID,
			RunID:            input.RunID,
			Iteration:        iter,
			Messages:         messages,
			SkipTools:        false,
			MemoryContext:    memoryContext,
			RetrieverContext: retrieverContext,
			Tools:            tools,
			Emit:             emit,
		}
		sel.Apply(&executeLLMInput, input.SubAgentDepth, llmUsage, false)
		llmStepID := fmt.Sprintf("%sllm-%d", input.stepPrefix, iter)
		llmResult, usedFB, err := rt.invokeLLMWithErrorControl(ctx, input, executeLLMInput, llmStepID, useFallback, policies, log)
		if err != nil {
			return nil, fmt.Errorf("llm call (iter %d): %w", iter, err)
		}
		if usedFB {
			useFallback = true
		}

		telemetry.Run.TotalLLMCalls++
		base.NoteLLMClientCall(telemetry, trackClients, llmResult.LLMClientName)
		llmUsage = base.MergeLLMUsage(llmUsage, llmResult.Usage)
		sel = sel.After(rt.AgentConfig.LLMSelector, input.LLMClient, llmResult.LLMClientName)
		if budgetErr := rt.checkBudget(ctx, input, telemetry, llmResult.Usage, iter, "llm"); budgetErr != nil {
			return &AgentLoopResult{Content: lastContent, LLMUsage: llmUsage, Telemetry: telemetry}, budgetErr
		}

		// Final response: no tool calls → done.
		if len(llmResult.ToolCalls) == 0 {
			messages = append(messages, interfaces.Message{
				Role:    interfaces.MessageRoleAssistant,
				Content: llmResult.Content,
			})
			lastContent = llmResult.Content
			break
		}

		// Max iterations: hook may grant more rounds; default is a final no-tools LLM call.
		if iter == maxIter-1 {
			names := make([]string, len(llmResult.ToolCalls))
			for i, tc := range llmResult.ToolCalls {
				names[i] = tc.ToolName
			}
			dec, decErr := runStep(ctx, input.stepRunner, fmt.Sprintf("%smax-iter-%d", input.stepPrefix, iter),
				func(stepCtx context.Context) (types.ErrorControlDecision, error) {
					return rt.DecideMaxIterations(stepCtx, types.MaxIterationsInfo{
						IterationCount: iter + 1,
						MaxIterations:  originalMaxIter,
						LastAction:     base.LastToolAction(names),
					}, iterationsExtended, log), nil
				})
			if decErr != nil {
				return nil, decErr
			}
			if dec.Action == types.ErrorControlExtendIterations {
				maxIter += dec.ExtraIterations
				iterationsExtended = true
				log.Info(ctx, "local: max iterations extended",
					slog.String("scope", "loop"),
					slog.Int("extra", dec.ExtraIterations),
					slog.Int("maxIterations", maxIter))
			} else {
				log.Info(ctx, "local: max iterations reached, forcing final LLM call without tools",
					slog.String("scope", "loop"),
					slog.Int("iteration", iter))
				finalMessageID := uuid.New().String()
				executeLLMInput := base.ExecuteLLMInput{
					Logger:           log,
					AgentName:        agentName,
					MessageID:        finalMessageID,
					RunID:            input.RunID,
					Iteration:        iter,
					Messages:         messages,
					SkipTools:        true,
					MemoryContext:    memoryContext,
					RetrieverContext: retrieverContext,
					Tools:            tools,
					Emit:             emit,
				}
				sel.Apply(&executeLLMInput, input.SubAgentDepth, llmUsage, true)
				finalLLMStepID := fmt.Sprintf("%sllm-final-%d", input.stepPrefix, iter)
				llmResult, _, err = rt.invokeLLMWithErrorControl(ctx, input, executeLLMInput, finalLLMStepID, useFallback, policies, log)
				if err != nil {
					return nil, fmt.Errorf("llm final call (iter %d): %w", iter, err)
				}
				base.NoteLLMClientCall(telemetry, trackClients, llmResult.LLMClientName)
				llmUsage = base.MergeLLMUsage(llmUsage, llmResult.Usage)
				if budgetErr := rt.checkBudget(ctx, input, telemetry, llmResult.Usage, iter, "llm-final"); budgetErr != nil {
					return &AgentLoopResult{Content: lastContent, LLMUsage: llmUsage, Telemetry: telemetry}, budgetErr
				}
				messages = append(messages, interfaces.Message{
					Role:    interfaces.MessageRoleAssistant,
					Content: llmResult.Content,
				})
				lastContent = llmResult.Content
				telemetry.Run.TotalLLMCalls++
				telemetry.Run.FinishReason = types.FinishReasonMaxIterations
				break
			}
		}

		// Append assistant message with tool call metadata for next iteration.
		assistantMsg := interfaces.Message{
			Role:      interfaces.MessageRoleAssistant,
			Content:   llmResult.Content,
			ToolCalls: make([]*interfaces.ToolCall, len(llmResult.ToolCalls)),
		}
		for i, tc := range llmResult.ToolCalls {
			assistantMsg.ToolCalls[i] = &interfaces.ToolCall{
				ToolCallID: tc.ToolCallID,
				ToolName:   tc.ToolName,
				Args:       tc.Args,
			}
		}
		messages = append(messages, assistantMsg)

		// Execute tools according to the requested execution mode.
		var toolResults []toolResult
		switch toolExecMode {
		case types.AgentToolExecutionModeParallel:
			toolResults, err = rt.executeToolsParallel(ctx, input, messageID, iter, llmResult.ToolCalls, policies, emit)
		case types.AgentToolExecutionModeSequential:
			toolResults, err = rt.executeToolsSequential(ctx, input, messageID, iter, llmResult.ToolCalls, policies, emit)
		default:
			return nil, fmt.Errorf("invalid tool execution mode %q: use %q or %q",
				toolExecMode,
				types.AgentToolExecutionModeParallel,
				types.AgentToolExecutionModeSequential)
		}
		if err != nil {
			return nil, err
		}

		for idx, result := range toolResults {
			messages = append(messages, result.message)
			tc := llmResult.ToolCalls[idx]
			if !tc.Unknown && tc.ToolKind.CountsTowardToolTelemetry() {
				telemetry.Tools.Record(tc.ToolName, result.failed)
			}
			base.ApplyToolCircuitResult(input.circuitBreaker, tc.Unknown, tc.ToolKind, tc.ToolName, tc.Args, result.failed, input.circuitNow)
			if tc.ToolKind == types.ToolKindRetriever {
				telemetry.Storage.TotalRetrieverSearches++
				telemetry.Storage.AgenticSearches++
				if result.failed {
					telemetry.Storage.FailedRetrieverSearches++
				}
			}
			if tc.ToolName == types.SaveMemoryToolName {
				if result.failed {
					telemetry.Storage.FailedMemoryStores++
				} else {
					telemetry.Storage.TotalMemoryStores++
				}
			}
		}
		if input.circuitBreaker != nil {
			snap, snapErr := runStep(ctx, input.stepRunner, fmt.Sprintf("%scb-%d", input.stepPrefix, iter),
				func(context.Context) (base.CircuitBreakerState, error) {
					return input.circuitBreaker.State(), nil
				})
			if snapErr != nil {
				return nil, snapErr
			}
			input.circuitBreaker.Restore(snap)
		}

		// Nested sub-agents accumulate into the shared tracker during their run.
		// Enforce here (like Temporal/Restate after tools), not only on the next parent LLM call.
		if budgetErr := rt.enforceBudgetIfExceeded(ctx, input, telemetry, iter); budgetErr != nil {
			return &AgentLoopResult{Content: lastContent, LLMUsage: llmUsage, Telemetry: telemetry}, budgetErr
		}

		if rt.conversationMemoryEnabled(input) && rt.AgentConfig.Session.ConversationSaveOnIteration && len(messages) > persistedMessageCount {
			rt.persistConversationMessages(ctx, input.ConversationID, messages[persistedMessageCount:])
			persistedMessageCount = len(messages)
		}
	}

	// Persist unsaved messages: full run when ConversationSaveOnIteration is false; final assistant only when true.
	if rt.conversationMemoryEnabled(input) && len(messages) > persistedMessageCount {
		rt.persistConversationMessages(ctx, input.ConversationID, messages[persistedMessageCount:])
	}

	if rt.RunEndMemoryStoreEnabled() {
		if err := executeWithPolicyErr(ctx, policies.Memory, func(attemptCtx context.Context) error {
			return rt.ExecuteMemoryStore(attemptCtx, base.ExecuteMemoryStoreInput{
				Logger:    log,
				RunID:     input.RunID,
				Iteration: 0,
				Scope:     input.MemoryScope,
				Messages:  messages,
			})
		}); err != nil {
			log.Warn(ctx, "local: memory store failed", slog.String("scope", "loop"), slog.Any("error", err))
			telemetry.Storage.FailedMemoryStores++
		} else {
			telemetry.Storage.TotalMemoryStores++
		}
	}

	log.Info(ctx, "local: agent run completed",
		slog.String("scope", "loop"),
		slog.String("agentName", agentName),
		slog.String("model", model),
		slog.Int("contentLen", len(lastContent)))

	telemetry.Run.CompletedAt = time.Now()

	return &AgentLoopResult{
		Content:   lastContent,
		LLMUsage:  llmUsage,
		Telemetry: telemetry,
		Actions:   actionSummary(input),
	}, nil
}

func (rt *LocalRuntime) conversationMemoryEnabled(input AgentLoopInput) bool {
	return input.ConversationID != "" && rt.AgentConfig.Session.Conversation != nil
}

// executeToolsParallel runs all tool calls concurrently and collects results in submission order.
// Errors from individual tools are returned as synthetic tool messages so the LLM can handle
// partial failures gracefully (same behaviour as the Temporal parallel branch).
func (rt *LocalRuntime) executeToolsParallel(
	ctx context.Context,
	input AgentLoopInput,
	messageID string,
	iteration int,
	toolCalls []base.ToolCallRequest,
	policies sdkruntime.ExecutionPolicies,
	emit func(events.AgentEvent),
) ([]toolResult, error) {
	rt.logger.Info(ctx, "local: tool execution (parallel)",
		slog.String("scope", "loop"),
		slog.Int("toolCount", len(toolCalls)))

	results := make([]toolResult, len(toolCalls))
	var verdicts []base.ActionVerdict
	if input.actionLedger != nil {
		var gateErr error
		verdicts, gateErr = rt.gateActionCalls(ctx, input, iteration, toolCalls, fmt.Sprintf("%saction-gate-%d", input.stepPrefix, iteration), emit)
		if gateErr != nil {
			return nil, gateErr
		}
	}
	var wg sync.WaitGroup

	for i := range toolCalls {
		wg.Add(1)
		go func(idx int, tc base.ToolCallRequest) {
			defer wg.Done()
			result, err := rt.executeSingleTool(ctx, input, messageID, iteration, idx, tc, policies, emit, verdictAt(verdicts, idx))
			if err != nil {
				rt.logger.Info(ctx, "local: parallel tool failed",
					slog.String("scope", "loop"),
					slog.Int("toolIndex", idx),
					slog.String("toolName", tc.ToolName),
					slog.Any("error", err))
				result.message = interfaces.Message{
					Role:       interfaces.MessageRoleTool,
					Content:    "Tool execution failed: " + err.Error(),
					ToolName:   tc.ToolName,
					ToolCallID: tc.ToolCallID,
				}
				result.failed = true
			}
			results[idx] = result
		}(i, toolCalls[i])
	}
	wg.Wait()
	if input.actionLedger != nil {
		if err := rt.recordActionCalls(ctx, input, verdicts, results, fmt.Sprintf("%saction-record-%d", input.stepPrefix, iteration)); err != nil {
			return nil, err
		}
	}
	return results, nil
}

// executeToolsSequential runs tool calls one at a time.
// Hard errors from individual tools become synthetic tool messages; the batch always continues.
func (rt *LocalRuntime) executeToolsSequential(
	ctx context.Context,
	input AgentLoopInput,
	messageID string,
	iteration int,
	toolCalls []base.ToolCallRequest,
	policies sdkruntime.ExecutionPolicies,
	emit func(events.AgentEvent),
) ([]toolResult, error) {
	rt.logger.Info(ctx, "local: tool execution (sequential)",
		slog.String("scope", "loop"),
		slog.Int("toolCount", len(toolCalls)))

	results := make([]toolResult, len(toolCalls))
	for idx, tc := range toolCalls {
		var verdict *base.ActionVerdict
		if input.actionLedger != nil {
			verdicts, gateErr := rt.gateActionCalls(ctx, input, iteration, []base.ToolCallRequest{tc}, fmt.Sprintf("%saction-gate-%d-%d", input.stepPrefix, iteration, idx), emit)
			if gateErr != nil {
				return nil, gateErr
			}
			verdict = verdictAt(verdicts, 0)
		}
		result, err := rt.executeSingleTool(ctx, input, messageID, iteration, idx, tc, policies, emit, verdict)
		if err != nil {
			rt.logger.Info(ctx, "local: sequential tool failed",
				slog.String("scope", "loop"),
				slog.Int("toolIndex", idx),
				slog.String("toolName", tc.ToolName),
				slog.Any("error", err))

			result.message = interfaces.Message{
				Role:       interfaces.MessageRoleTool,
				Content:    "Tool execution failed: " + err.Error(),
				ToolName:   tc.ToolName,
				ToolCallID: tc.ToolCallID,
			}
			result.failed = true
		}
		results[idx] = result
		if input.actionLedger != nil && verdict != nil {
			if err := rt.recordActionCalls(ctx, input, []base.ActionVerdict{*verdict}, []toolResult{result}, fmt.Sprintf("%saction-record-%d-%d", input.stepPrefix, iteration, idx)); err != nil {
				return nil, err
			}
		}
	}
	return results, nil
}

// executeSingleTool runs the full lifecycle for one tool call:
// authorize → approval (if needed) → execute, emitting TOOL_CALL_* events throughout.
// The caller must pass the already-resolved execution policies to avoid recomputing them per tool call.
func (rt *LocalRuntime) executeSingleTool(
	ctx context.Context,
	input AgentLoopInput,
	messageID string,
	iteration int,
	idx int,
	tc base.ToolCallRequest,
	policies sdkruntime.ExecutionPolicies,
	emit func(events.AgentEvent),
	verdict *base.ActionVerdict,
) (toolResult, error) {
	log := rt.logger
	tools := input.Tools

	emitToolEndThenResult := func(toolCallID, content string) {
		emit(events.NewAgentToolCallEndEvent(toolCallID))
		emit(events.NewAgentToolCallResultEvent(messageID, toolCallID, content, string(interfaces.MessageRoleTool)))
	}

	// TOOL_CALL_START
	emit(events.NewAgentToolCallStartEvent(tc.ToolCallID, tc.ToolName, messageID))

	// TOOL_CALL_ARGS (only when non-trivial args)
	if argsJSON, err := json.Marshal(tc.Args); err == nil {
		s := string(argsJSON)
		if s != "" && s != "null" && s != "{}" {
			emit(events.NewAgentToolCallArgsEvent(tc.ToolCallID, s))
		}
	}

	var deferralRes *types.ActionResolution
	if verdict != nil && verdict.Result == actionpolicy.ResultDeny {
		if verdict.Cause == actionpolicy.CauseUnknownTool && !tc.Unknown {
			rt.NoteUnknownTool(ctx, log, tc.ToolName)
		}
		cause := verdict.Cause
		if cause == "" {
			cause = actionpolicy.CausePolicyDenied
		}
		content := base.ActionToolMessage(cause, verdict.Reason, "", tc.ToolName)
		emitToolEndThenResult(tc.ToolCallID, content)
		return policyDeniedResult(verdict, tc, content, cause), nil
	}
	if verdict != nil && verdict.Result == actionpolicy.ResultDefer {
		resolution, waitErr := rt.waitActionDeferral(ctx, input, iteration, idx, tc, verdict)
		if waitErr != nil {
			return toolResult{failed: true}, waitErr
		}
		if resolution.Status == types.ApprovalStatusApproved {
			deferralRes = &resolution
			if base.HumanDeferralApproved(resolution) {
				verdict.SkipApproval = true
			}
		} else {
			cause, note := base.DeferralCause(resolution)
			content := base.ActionToolMessage(cause, verdict.Reason, note, tc.ToolName)
			if cause == actionpolicy.CauseApprovalUnavailable {
				content = msgToolApprovalUnavailable
			}
			emitToolEndThenResult(tc.ToolCallID, content)
			done := policyDeniedResult(verdict, tc, content, cause)
			done.completion = base.DeferralCompletion(verdict, content, cause, resolution)
			return done, nil
		}
	}
	if verdict != nil && verdict.Result == actionpolicy.ResultModify && verdict.Args != nil {
		tc.Args = verdict.Args
	}

	if base.IsUnknownTool(tc, tools) {
		if !tc.Unknown {
			rt.NoteUnknownTool(ctx, log, tc.ToolName)
		}
		content := base.UnknownToolMessage(tc.ToolName)
		emitToolEndThenResult(tc.ToolCallID, content)
		return skippedToolResult(verdict, tc, content, actionpolicy.CauseUnknownTool), nil
	}

	if input.circuitBreaker != nil && base.CountsTowardCircuitBreaker(tc.Unknown, tc.ToolKind) &&
		input.circuitBreaker.IsTripped(tc.ToolName, input.circuitNow) {
		rt.NoteCircuitSkip(ctx, log, tc.ToolName)
		content := base.CircuitBreakerSkippedMessage(tc.ToolName)
		emitToolEndThenResult(tc.ToolCallID, content)
		return skippedToolResult(verdict, tc, content, actionpolicy.CauseCircuitOpen), nil
	}

	// Authorization check.
	authResult, err := executeWithPolicy(ctx, policies.ToolAuth, func(attemptCtx context.Context) (base.AuthorizeResult, error) {
		return rt.AuthorizeTool(attemptCtx, log, tools, tc.ToolName, tc.Args)
	})
	if err != nil {
		return toolResult{
			message: interfaces.Message{},
			failed:  true,
		}, fmt.Errorf("tool authorization error for %q: %w", tc.ToolName, err)
	}
	if !authResult.Allowed {
		content := msgToolUnauthorized
		if authResult.Reason != "" {
			content = fmt.Sprintf("%s Reason: %s", content, authResult.Reason)
		}
		log.Info(ctx, "local: tool authorization denied",
			slog.String("scope", "loop"),
			slog.String("toolName", tc.ToolName),
			slog.String("reason", authResult.Reason))
		emitToolEndThenResult(tc.ToolCallID, content)
		return skippedToolResult(verdict, tc, content, actionpolicy.CauseAuthorizationDenied), nil
	}

	// Determine whether this tool call is a sub-agent delegation.
	subAgentRoute, isSubAgent := input.SubAgentRoutes[tc.ToolName]

	// Approval gate when the policy stepped up or the tool asks for approval.
	// A deferral a person approved is not asked again.
	approvalStatus := types.ApprovalStatusApproved
	approvalKind := string(types.ApprovalRequestNameTool)
	if isSubAgent {
		approvalKind = string(types.ApprovalRequestNameSubAgent)
	}
	var approvalPaused bool
	needsPause := tc.NeedsApproval || (verdict != nil && verdict.Result == actionpolicy.ResultStepUp)
	if verdict != nil && verdict.SkipApproval {
		needsPause = false
	}
	if needsPause {
		approvalPaused = true
		// No channel (non-streaming Execute) and no handler: skip approval.
		if input.ChannelName == "" && input.ApprovalHandler == nil {
			approvalStatus = types.ApprovalStatusUnavailable
		} else if input.stepRunner != nil {
			// Durable path: a single non-blocking RunStep per approval — see
			// durableApprovalWait. Never selects/blocks; ErrStepPending suspends just this
			// step (durable-go persists StepStatusWaiting) until a later
			// durable.CompleteStep call (from LocalRuntime.approve or the handler's Respond
			// callback here) delivers the decision, which becomes this step's cached result.
			stepID := fmt.Sprintf("%sapproval-%d-%d", input.stepPrefix, iteration, idx)
			buildEvent := func(token string) events.AgentEvent {
				if isSubAgent {
					return events.NewAgentCustomEvent(string(events.AgentCustomEventNameSubAgentDelegation),
						events.AgentCustomEventDelegationValue{
							AgentName:     rt.AgentSpec.Name,
							SubAgentName:  tc.ToolDisplayName,
							Args:          tc.Args,
							ApprovalToken: token,
						})
				}
				return events.NewAgentCustomEvent(string(events.AgentCustomEventNameToolApproval),
					events.AgentCustomEventApprovalValue{
						AgentName:       rt.AgentSpec.Name,
						ToolCallID:      tc.ToolCallID,
						ToolName:        tc.ToolName,
						ToolDisplayName: tc.ToolDisplayName,
						Args:            tc.Args,
						ApprovalToken:   token,
					})
			}
			buildRequest := func(token string) *types.ApprovalRequest {
				if isSubAgent {
					return &types.ApprovalRequest{
						Name: types.ApprovalRequestNameSubAgent,
						Value: types.SubAgentDelegationApprovalRequestValue{
							AgentName:     rt.AgentSpec.Name,
							SubAgentName:  tc.ToolDisplayName,
							Args:          tc.Args,
							ApprovalToken: token,
						},
					}
				}
				return &types.ApprovalRequest{
					Name: types.ApprovalRequestNameTool,
					Value: types.ToolApprovalRequestValue{
						AgentName:       rt.AgentSpec.Name,
						ToolCallID:      tc.ToolCallID,
						ToolName:        tc.ToolName,
						ToolDisplayName: tc.ToolDisplayName,
						Args:            tc.Args,
						ApprovalToken:   token,
					},
				}
			}
			name := types.ApprovalRequestNameTool
			if isSubAgent {
				name = types.ApprovalRequestNameSubAgent
			}
			status, err := rt.durableApprovalWait(ctx, input, stepID, name, buildEvent, buildRequest)
			if err != nil {
				return toolResult{message: interfaces.Message{}, failed: true}, err
			}
			approvalStatus = status
		} else {
			// Non-durable path: unchanged blocking-channel behavior.
			approvalTimeout := rt.approvalTaskTimeout()
			approvalTimer := time.NewTimer(approvalTimeout)
			defer approvalTimer.Stop()

			// Generate a token and register a resolve channel so either path can unblock:
			//   - Streaming: caller receives CUSTOM event with token, calls StreamHandle.Approve
			//   - Non-streaming with handler: handler calls approvalReq.Respond(status) directly
			token := uuid.New().String()
			resultCh := make(chan types.ApprovalStatus, 1)
			rt.pendingApprovals.Store(token, resultCh)
			defer rt.pendingApprovals.Delete(token)

			respond := func(status types.ApprovalStatus) error {
				select {
				case resultCh <- status:
				default:
				}
				return nil
			}

			if isSubAgent {
				approvalReq := &types.ApprovalRequest{
					Name: types.ApprovalRequestNameSubAgent,
					Value: types.SubAgentDelegationApprovalRequestValue{
						AgentName:     rt.AgentSpec.Name,
						SubAgentName:  tc.ToolDisplayName,
						Args:          tc.Args,
						ApprovalToken: token,
					},
					Respond: respond,
				}
				emit(events.NewAgentCustomEvent(string(events.AgentCustomEventNameSubAgentDelegation),
					events.AgentCustomEventDelegationValue{
						AgentName:     rt.AgentSpec.Name,
						SubAgentName:  tc.ToolDisplayName,
						Args:          tc.Args,
						ApprovalToken: token,
					}))
				if input.ApprovalHandler != nil {
					approvalCtx, approvalCancel := context.WithTimeout(ctx, approvalTimeout)
					input.ApprovalHandler(approvalCtx, approvalReq)
					approvalCancel()
				}
			} else {
				approvalReq := &types.ApprovalRequest{
					Name: types.ApprovalRequestNameTool,
					Value: types.ToolApprovalRequestValue{
						AgentName:       rt.AgentSpec.Name,
						ToolCallID:      tc.ToolCallID,
						ToolName:        tc.ToolName,
						ToolDisplayName: tc.ToolDisplayName,
						Args:            tc.Args,
						ApprovalToken:   token,
					},
					Respond: respond,
				}
				emit(events.NewAgentCustomEvent(string(events.AgentCustomEventNameToolApproval),
					events.AgentCustomEventApprovalValue{
						AgentName:       rt.AgentSpec.Name,
						ToolCallID:      tc.ToolCallID,
						ToolName:        tc.ToolName,
						ToolDisplayName: tc.ToolDisplayName,
						Args:            tc.Args,
						ApprovalToken:   token,
					}))
				if input.ApprovalHandler != nil {
					approvalCtx, approvalCancel := context.WithTimeout(ctx, approvalTimeout)
					input.ApprovalHandler(approvalCtx, approvalReq)
					approvalCancel()
				}
			}
			// Streaming path: handler is nil; caller calls StreamHandle.Approve(token, status) → resultCh.

			select {
			case status := <-resultCh:
				approvalStatus = status
			case <-ctx.Done():
				return toolResult{
					message: interfaces.Message{},
					failed:  true,
				}, ctx.Err()
			case <-approvalTimer.C:
				approvalStatus = types.ApprovalStatusTimedOut
			}
		}
	}

	var content string
	var childCompletion base.ActionCompletion
	var observed base.ActionObservation
	failed := false
	switch approvalStatus {
	case types.ApprovalStatusApproved:
		if isSubAgent {
			delegationName := strings.TrimSpace(subAgentRoute.name)
			if delegationName == "" {
				delegationName = tc.ToolName
			}
			if input.SubAgentDepth >= input.MaxSubAgentDepth {
				log.Warn(ctx, "local: sub-agent delegation refused (max depth)",
					slog.String("scope", "loop"),
					slog.Int("depth", input.SubAgentDepth),
					slog.Int("maxDepth", input.MaxSubAgentDepth),
					slog.String("toolName", tc.ToolName))
				content = fmt.Sprintf("Sub-agent delegation refused: maximum nesting depth (%d) reached.", input.MaxSubAgentDepth)
				if verdict != nil {
					childCompletion = base.FailedCompletion(verdict.ToolCallID, content, content)
					childCompletion.Cause = actionpolicy.CauseDepthLimit
				}
			} else if subAgentRoute.runtime != nil {
				query := base.SubAgentQuery(tc.Args)
				log.Info(ctx, "local: delegating to sub-agent",
					slog.String("scope", "loop"),
					slog.String("toolName", tc.ToolName),
					slog.String("delegationName", delegationName),
					slog.Int("depth", input.SubAgentDepth+1))
				emit(events.NewAgentStepStartedEvent(delegationName))
				subResult, execErr := executeWithPolicy(ctx, rt.subAgentExecutionPolicy(), func(attemptCtx context.Context) (*AgentLoopResult, error) {
					agentID := ""
					if rt.AgentConfig.ActionPolicy != nil {
						agentID = rt.AgentConfig.ActionPolicy.AgentID
					}
					return subAgentRoute.runtime.executeAgentLoop(attemptCtx, AgentLoopInput{
						UserPrompt:       query,
						RunID:            uuid.New().String(),
						StreamingEnabled: input.StreamingEnabled,
						ChannelName:      input.ChannelName,
						EventTypes:       input.EventTypes,
						ApprovalHandler:  input.ApprovalHandler,
						MemoryScope:      base.SubAgentScope(input.MemoryScope, delegationName),
						SubAgentRoutes:   subAgentRoute.children,
						SubAgentDepth:    input.SubAgentDepth + 1,
						MaxSubAgentDepth: input.MaxSubAgentDepth,
						Tools:            subAgentRoute.tools,
						BudgetTracker:    input.BudgetTracker,
						EnforceBudget:    false,
						Action:           childActionContext(input, agentID, rt.AgentSpec.Name, tc, query),
						// A sub-agent has no durable.Task of its own — its LLM/tool calls
						// become steps on the same parent run, sharing stepRunner but
						// namespaced under a prefix unique to this delegation call site
						// and retry attempt so they cannot collide with the parent's own
						// steps, a sibling delegation's, or an earlier attempt's.
						stepRunner:        input.stepRunner,
						stepPrefix:        fmt.Sprintf("%ssubagent-%d-%d-a%d/", input.stepPrefix, iteration, idx, policyAttempt(attemptCtx)),
						budgetApprovalSeq: input.budgetApprovalSeq,
						circuitBreaker:    input.circuitBreaker,
						eventBus:          input.eventBus,
					})
				})
				emit(events.NewAgentStepFinishedEvent(delegationName))
				if execErr != nil {
					errText := execErr.Error()
					if errors.Is(execErr, types.ErrBudgetExceeded) {
						// Nested child stopped after shared budget Add; parent enforces after tools.
						if subResult != nil && strings.TrimSpace(subResult.Content) != "" {
							content = subResult.Content
						} else {
							content = "Sub-agent stopped: per-run budget exceeded."
						}
						errText = content
					} else {
						content = "Sub-agent execution failed: " + errText
					}
					if verdict != nil {
						childCompletion = base.FailedCompletion(verdict.ToolCallID, content, errText)
						if subResult != nil {
							child := base.ChildActionCompletion(verdict.ToolCallID, subResult.Actions)
							childCompletion.Child = child.Child
							childCompletion.ChildLabels = child.ChildLabels
						}
					}
				} else {
					content = subResult.Content
					if verdict != nil {
						childCompletion = base.ChildActionCompletion(verdict.ToolCallID, subResult.Actions)
					}
				}
			} else {
				content = "Sub-agent delegation not available for this runtime."
				if verdict != nil {
					childCompletion = base.FailedCompletion(verdict.ToolCallID, content, content)
				}
			}
		} else {
			log.Info(ctx, "local: executing tool",
				slog.String("scope", "loop"),
				slog.String("tool", tc.ToolName),
				slog.String("toolCallID", tc.ToolCallID))
			toolPolicy := rt.toolExecutionPolicy(tc.ToolKind, policies)
			toolStepID := fmt.Sprintf("%stool-exec-%d-%d", input.stepPrefix, iteration, idx)
			if verdict != nil {
				out, execErr := runStep(ctx, input.stepRunner, toolStepID, func(stepCtx context.Context) (base.ActionToolOutput, error) {
					return executeWithPolicy(stepCtx, toolPolicy, func(attemptCtx context.Context) (base.ActionToolOutput, error) {
						obs := rt.actionObservation(input, tc, iteration, verdict)
						text, err := rt.ExecuteTool(attemptCtx, base.ExecuteToolInput{
							Logger: log, Tools: tools, ToolName: tc.ToolName, Args: tc.Args,
							ToolCallID: tc.ToolCallID, RunID: input.RunID, Iteration: iteration, Action: obs,
						}, input.MemoryScope)
						if err != nil {
							return base.ActionToolOutput{}, err
						}
						return base.NewActionToolOutput(text, obs), nil
					})
				})
				if execErr != nil {
					content = "Tool execution failed: " + execErr.Error()
					failed = true
				} else {
					content = out.Content
					observed = out.Observation()
				}
			} else {
				result, execErr := runStep(ctx, input.stepRunner, toolStepID, func(stepCtx context.Context) (string, error) {
					return executeWithPolicy(stepCtx, toolPolicy, func(attemptCtx context.Context) (string, error) {
						return rt.ExecuteTool(attemptCtx, base.ExecuteToolInput{
							Logger:     log,
							Tools:      tools,
							ToolName:   tc.ToolName,
							Args:       tc.Args,
							ToolCallID: tc.ToolCallID,
							RunID:      input.RunID,
							Iteration:  iteration,
						}, input.MemoryScope)
					})
				})
				if execErr != nil {
					content = "Tool execution failed: " + execErr.Error()
					failed = true
				} else {
					content = result
				}
			}
		}
	case types.ApprovalStatusRejected:
		content = msgToolRejected
	case types.ApprovalStatusUnavailable:
		content = msgToolApprovalUnavailable
	case types.ApprovalStatusTimedOut:
		content = msgToolApprovalTimedOut
	default:
		return toolResult{
			message: interfaces.Message{},
			failed:  true,
		}, fmt.Errorf("unexpected approval status %q for tool %q", approvalStatus, tc.ToolName)
	}

	emitToolEndThenResult(tc.ToolCallID, content)
	done := toolResult{
		message: interfaces.Message{
			Role:       interfaces.MessageRoleTool,
			Content:    content,
			ToolName:   tc.ToolName,
			ToolCallID: tc.ToolCallID,
		},
		failed:     failed,
		completion: childCompletion,
	}
	if verdict != nil {
		done.completion = base.AnnotateOutcome(done.completion, verdict.ToolCallID, content, failed, observed, tc.Args, verdict, deferralRes, base.StepUpClose{
			Paused: approvalPaused, Kind: approvalKind, Status: approvalStatus,
		})
	}
	return done, nil
}

// persistConversationMessages stores messages in the conversation store.
// Logs per-message failures and continues; does not fail the run.
func (rt *LocalRuntime) persistConversationMessages(ctx context.Context, conversationID string, messages []interfaces.Message) {
	conv := rt.AgentConfig.Session.Conversation
	if conv == nil || len(messages) == 0 {
		return
	}

	ctx, span := rt.Tracer.StartSpan(ctx, "conversation.add_messages",
		interfaces.Attribute{Key: "conversation.id", Value: conversationID},
		interfaces.Attribute{Key: "message.count", Value: len(messages)},
	)
	defer span.End()

	failCount := 0
	conversationPolicy := rt.executionPolicies().Conversation
	_ = executeWithPolicyErr(ctx, conversationPolicy, func(attemptCtx context.Context) error {
		for _, msg := range messages {
			if err := conv.AddMessage(attemptCtx, conversationID, msg); err != nil {
				failCount++
				rt.logger.Warn(ctx, "local: add conversation message failed",
					slog.String("scope", "loop"),
					slog.String("conversationID", conversationID),
					slog.Any("error", err))
			}
		}
		return nil
	})
	if failCount > 0 {
		span.SetAttribute("failed.count", failCount)
	}
}

// executeWithPolicy runs the given operation under the rules of the supplied [ExecutionPolicy],
// mirroring Temporal activity semantics locally. Each attempt gets a child context whose deadline
// is policy.Timeout; the parent context cancelling short-circuits the loop immediately.
// Between attempts the function waits with exponential backoff (InitialInterval, BackoffCoefficient,
// MaximumInterval from policy.Retry). The last error is returned when all attempts are exhausted.
func executeWithPolicy[T any](ctx context.Context, policy sdkruntime.ExecutionPolicy, operation func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	attempts := policy.MaxAttempts
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	backoff := policy.Retry.InitialInterval

	for attempt := 1; attempt <= attempts; attempt++ {
		attemptCtx := ctx
		var cancel context.CancelFunc
		if policy.Timeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, policy.Timeout)
		}
		attemptCtx = contextWithPolicyAttempt(attemptCtx, attempt)

		result, err := operation(attemptCtx)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return result, nil
		}
		if errors.Is(err, types.ErrGuardrailBlocked) || base.IsLLMSelectAbort(err) ||
			errors.Is(err, types.ErrActionPolicyUnavailable) || errors.Is(err, actionpolicy.ErrSessionConflict) {
			return zero, err
		}
		lastErr = err

		if ctx.Err() != nil {
			return zero, ctx.Err()
		}

		if attempt >= attempts {
			break
		}

		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(backoff):
		}

		next := time.Duration(float64(backoff) * policy.Retry.BackoffCoefficient)
		if next > policy.Retry.MaximumInterval {
			backoff = policy.Retry.MaximumInterval
		} else {
			backoff = next
		}
	}
	return zero, lastErr
}

type policyAttemptKey struct{}

func contextWithPolicyAttempt(ctx context.Context, attempt int) context.Context {
	return context.WithValue(ctx, policyAttemptKey{}, attempt)
}

func policyAttempt(ctx context.Context) int {
	n, _ := ctx.Value(policyAttemptKey{}).(int)
	if n < 1 {
		return 1
	}
	return n
}

// executeWithPolicyErr is a convenience wrapper around [executeWithPolicy] for operations that return only an error.
// Use this instead of executeWithPolicy when there is no meaningful return value.
func executeWithPolicyErr(ctx context.Context, policy sdkruntime.ExecutionPolicy, operation func(ctx context.Context) error) error {
	_, err := executeWithPolicy(ctx, policy, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, operation(ctx)
	})
	return err
}

func (rt *LocalRuntime) invokeLLM(
	ctx context.Context,
	input AgentLoopInput,
	in base.ExecuteLLMInput,
	stepID string,
	useFallback bool,
	policies sdkruntime.ExecutionPolicies,
) (*base.LLMResult, error) {
	if useFallback {
		client, err := rt.ResolveLLMClient(true)
		if err != nil {
			return nil, err
		}
		in.Client = client
	}
	res, err := runStep(ctx, input.stepRunner, stepID, func(stepCtx context.Context) (*base.LLMResult, error) {
		if input.StreamingEnabled {
			return executeWithPolicy(stepCtx, policies.LLM, func(attemptCtx context.Context) (*base.LLMResult, error) {
				return rt.ExecuteLLMStream(attemptCtx, in)
			})
		}
		return executeWithPolicy(stepCtx, policies.LLM, func(attemptCtx context.Context) (*base.LLMResult, error) {
			return rt.ExecuteLLM(attemptCtx, in)
		})
	})
	return res, base.RestoreLLMSelectAbort(err)
}

func (rt *LocalRuntime) invokeLLMWithErrorControl(
	ctx context.Context,
	input AgentLoopInput,
	in base.ExecuteLLMInput,
	stepID string,
	useFallback bool,
	policies sdkruntime.ExecutionPolicies,
	log logger.Logger,
) (*base.LLMResult, bool, error) {
	result, err := rt.invokeLLM(ctx, input, in, stepID, useFallback, policies)
	if err == nil {
		return result, useFallback, nil
	}
	if errors.Is(err, types.ErrGuardrailBlocked) || base.IsLLMSelectAbort(err) {
		return nil, useFallback, err
	}
	if useFallback {
		return nil, true, err
	}
	useFB, recErr := runStep(ctx, input.stepRunner, stepID+"-failure", func(stepCtx context.Context) (bool, error) {
		dec := rt.DecideLLMFailure(stepCtx, types.LLMFailureInfo{
			Attempt: base.LLMPolicyAttempts(policies.LLM.MaxAttempts),
			Err:     err,
		}, log)
		if dec.Action != types.ErrorControlFallbackModel {
			return false, err
		}
		return true, nil
	})
	if recErr != nil {
		return nil, false, recErr
	}
	result, err = rt.invokeLLM(ctx, input, in, stepID+"-fallback", true, policies)
	if err != nil {
		return nil, true, err
	}
	return result, useFB, nil
}

// executionPolicies merges the agent's ExecutionConfig overrides onto SDK defaults and converts them to
// fully populated [ExecutionPolicy] values for every agent loop operation.
func (rt *LocalRuntime) executionPolicies() sdkruntime.ExecutionPolicies {
	return sdkruntime.ResolveExecutionPolicies(rt.AgentConfig.ExecutionConfigs)
}

// toolExecutionPolicy returns the execution policy for a tool execution operation based on tool kind.
// MCP and A2A tools use their dedicated policies; all other tools use the generic ToolExecute policy.
func (rt *LocalRuntime) toolExecutionPolicy(kind types.ToolKind, policies sdkruntime.ExecutionPolicies) sdkruntime.ExecutionPolicy {
	switch kind {
	case types.ToolKindMCP:
		return policies.MCP
	case types.ToolKindA2A:
		return policies.A2A
	default:
		return policies.ToolExecute
	}
}

// approvalTaskTimeout returns the effective approval deadline, clamped to [types.MaxApprovalTimeout].
// When ApprovalTimeout is not configured it defaults to MaxApprovalTimeout.
func (rt *LocalRuntime) approvalTaskTimeout() time.Duration {
	timeout := rt.AgentConfig.Limits.ApprovalTimeout
	if timeout == 0 {
		timeout = types.MaxApprovalTimeout
	}
	if timeout > types.MaxApprovalTimeout {
		timeout = types.MaxApprovalTimeout
	}
	return timeout
}

// subAgentExecutionPolicy returns the execution policy for a sub-agent delegation operation.
// The sub-agent policy is derived from the already-resolved execution policies; when its timeout
// is still zero (no agent or SDK override set one), the agent run timeout is used as the ceiling.
func (rt *LocalRuntime) subAgentExecutionPolicy() sdkruntime.ExecutionPolicy {
	policy := rt.executionPolicies().SubAgent
	if policy.Timeout == 0 && rt.AgentConfig.Limits.Timeout > 0 {
		policy.Timeout = rt.AgentConfig.Limits.Timeout
	}
	return policy
}

// checkBudget runs after each LLM call. Parent runs (EnforceBudget) add usage and apply
// OnExceeded. Nested sub-agents only accumulate into the shared tracker; on breach they
// return ErrBudgetExceeded so the child stops and the parent can enforce after tools.
func (rt *LocalRuntime) checkBudget(
	ctx context.Context,
	input AgentLoopInput,
	telemetry *types.AgentTelemetry,
	usage *interfaces.LLMUsage,
	iteration int,
	phase string,
) error {
	if input.BudgetTracker == nil {
		return nil
	}
	if !input.EnforceBudget {
		if err := input.BudgetTracker.Add(usage); err != nil {
			return fmt.Errorf("%w: %s", types.ErrBudgetExceeded, err.Error())
		}
		return nil
	}
	budgetErr := input.BudgetTracker.Add(usage)
	if budgetErr == nil {
		return nil
	}
	return rt.applyBudgetExceeded(ctx, input, telemetry, budgetErr, iteration, phase)
}

// enforceBudgetIfExceeded applies OnExceeded when the shared tracker is already over limits
// (e.g. after a nested sub-agent accumulated past the parent budget).
func (rt *LocalRuntime) enforceBudgetIfExceeded(
	ctx context.Context,
	input AgentLoopInput,
	telemetry *types.AgentTelemetry,
	iteration int,
) error {
	if !input.EnforceBudget || input.BudgetTracker == nil {
		return nil
	}
	budgetErr := input.BudgetTracker.Check()
	if budgetErr == nil {
		return nil
	}
	return rt.applyBudgetExceeded(ctx, input, telemetry, budgetErr, iteration, "tools")
}

func (rt *LocalRuntime) applyBudgetExceeded(
	ctx context.Context,
	input AgentLoopInput,
	telemetry *types.AgentTelemetry,
	budgetErr error,
	iteration int,
	phase string,
) error {
	cfg := rt.AgentConfig.Limits.Budget
	action := types.BudgetStopRun
	if cfg != nil && cfg.OnExceeded != "" {
		action = cfg.OnExceeded
	}

	var budgetExcErr *base.BudgetExceededError
	errors.As(budgetErr, &budgetExcErr)

	kind := types.BudgetExceededKindTokens
	var totalTokens int64
	var totalCostUSD float64
	if budgetExcErr != nil {
		kind = budgetExcErr.Kind
		totalTokens = budgetExcErr.TotalTokens
		totalCostUSD = budgetExcErr.TotalCostUSD
	} else {
		totalTokens, totalCostUSD = input.BudgetTracker.Totals()
	}

	approvalsExhausted := action == types.BudgetWaitForApproval && input.BudgetTracker.ApprovalsExhausted()
	approvalCount := input.BudgetTracker.ApprovalCount()

	kindAttr := interfaces.Attribute{Key: types.MetricAttrBudgetKind, Value: string(kind)}
	actionAttr := interfaces.Attribute{Key: types.MetricAttrBudgetAction, Value: string(action)}

	rt.Metrics.IncrementCounter(ctx, types.MetricBudgetExceeded, kindAttr, actionAttr)

	rt.logger.Warn(ctx, "local: per-run budget exceeded",
		slog.String("scope", "loop"),
		slog.String("action", string(action)),
		slog.String("budget.kind", string(kind)),
		slog.Int64("budget.total_tokens", int64(totalTokens)),
		slog.Float64("budget.total_cost_usd", totalCostUSD),
		slog.Int("budget.approval_count", approvalCount),
		slog.Bool("budget.approvals_exhausted", approvalsExhausted),
		slog.String("detail", budgetErr.Error()))

	hooks.RunOnBudgetExceeded(ctx, rt.AgentConfig.Hooks, hooks.OnBudgetExceededHookInput{
		RunMeta:            hooks.RunMeta{RunID: input.RunID},
		Kind:               kind,
		TotalTokens:        totalTokens,
		TotalCostUSD:       totalCostUSD,
		Action:             action,
		ApprovalCount:      approvalCount,
		ApprovalsExhausted: approvalsExhausted,
	})

	if action == types.BudgetWaitForApproval && !approvalsExhausted {
		rt.Metrics.IncrementCounter(ctx, types.MetricBudgetApprovalRequested, kindAttr)
		status := rt.awaitBudgetApprovalStatus(ctx, input, budgetErr.Error(), iteration, phase)
		switch status {
		case types.ApprovalStatusApproved:
			rt.Metrics.IncrementCounter(ctx, types.MetricBudgetApprovalApproved, kindAttr)
			input.BudgetTracker.AdvanceWatermark()
			return nil
		case types.ApprovalStatusTimedOut:
			rt.Metrics.IncrementCounter(ctx, types.MetricBudgetApprovalTimedOut, kindAttr)
		case types.ApprovalStatusUnavailable:
			rt.Metrics.IncrementCounter(ctx, types.MetricBudgetApprovalUnavailable, kindAttr)
			rt.logger.Warn(ctx, "local: budget approval unavailable (no subscriber); stopping run",
				slog.String("scope", "loop"))
			telemetry.Run.FinishReason = types.FinishReasonBudgetExceeded
			return fmt.Errorf("%w: %s", types.ErrBudgetApprovalUnavailable, budgetErr.Error())
		default:
			rt.Metrics.IncrementCounter(ctx, types.MetricBudgetApprovalRejected, kindAttr)
		}
	} else if action == types.BudgetWaitForApproval && approvalsExhausted {
		rt.Metrics.IncrementCounter(ctx, types.MetricBudgetApprovalExhausted, kindAttr)
		rt.logger.Warn(ctx, "local: budget approval limit exhausted; stopping run",
			slog.String("scope", "loop"),
			slog.Int("budget.max_approvals", cfg.MaxApprovals))
	}

	telemetry.Run.FinishReason = types.FinishReasonBudgetExceeded
	return fmt.Errorf("%w: %w", types.ErrBudgetExceeded, budgetErr)
}

// awaitBudgetApprovalStatus sends a CUSTOM budget_approval event and invokes the approval
// handler. Returns the resolved ApprovalStatus. Returns ApprovalStatusUnavailable when
// there is no subscriber connected (channel empty and no handler configured).
//
// Durable mode (input.stepRunner != nil) wraps the wait in a RunStep keyed by iteration
// and phase (see nextBudgetApprovalStepID) so the pause, and the eventual decision, survive
// a process restart: see durableApprovalWait for the shared two-phase (emit-then-pending,
// decide-via-CompleteStep) design also used for tool/sub-agent approvals.
func (rt *LocalRuntime) awaitBudgetApprovalStatus(ctx context.Context, input AgentLoopInput, detail string, iteration int, phase string) types.ApprovalStatus {
	hasChannel := strings.TrimSpace(input.ChannelName) != ""
	if input.ApprovalHandler == nil && !hasChannel {
		return types.ApprovalStatusUnavailable
	}

	tokens, costUSD := input.BudgetTracker.Totals()
	buildEvent := func(token string) events.AgentEvent {
		return events.NewAgentCustomEvent(string(events.AgentCustomEventNameBudget),
			events.AgentCustomEventBudgetValue{
				AgentName:     rt.AgentSpec.Name,
				Detail:        detail,
				TotalTokens:   tokens,
				CostUSD:       costUSD,
				ApprovalToken: token,
			})
	}

	if stepID := nextBudgetApprovalStepID(input.stepPrefix, input.budgetApprovalSeq); stepID != "" {
		status, err := rt.durableApprovalWait(ctx, input, stepID, types.ApprovalRequestNameBudget, buildEvent, func(token string) *types.ApprovalRequest {
			return &types.ApprovalRequest{
				Name: types.ApprovalRequestNameBudget,
				Value: types.BudgetApprovalRequestValue{
					AgentName:     rt.AgentSpec.Name,
					Detail:        detail,
					TotalTokens:   tokens,
					CostUSD:       costUSD,
					ApprovalToken: token,
				},
			}
		})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return types.ApprovalStatusTimedOut
			}
			return types.ApprovalStatusRejected
		}
		return status
	}

	// Non-durable path: unchanged blocking-channel behavior.
	token := uuid.New().String()
	resultCh := make(chan types.ApprovalStatus, 1)
	respond := func(status types.ApprovalStatus) error {
		select {
		case resultCh <- status:
		default:
		}
		return nil
	}
	approvalReq := &types.ApprovalRequest{
		Name: types.ApprovalRequestNameBudget,
		Value: types.BudgetApprovalRequestValue{
			AgentName:     rt.AgentSpec.Name,
			Detail:        detail,
			TotalTokens:   tokens,
			CostUSD:       costUSD,
			ApprovalToken: token,
		},
		Respond: respond,
	}

	rt.pendingApprovals.Store(token, resultCh)
	defer rt.pendingApprovals.Delete(token)

	rt.publishInputEvent(ctx, input, buildEvent(token))

	if input.ApprovalHandler != nil {
		approvalTimeout := rt.approvalTaskTimeout()
		approvalCtx, cancel := context.WithTimeout(ctx, approvalTimeout)
		input.ApprovalHandler(approvalCtx, approvalReq)
		cancel()
	} else if !hasChannel {
		return types.ApprovalStatusUnavailable
	}

	timer := time.NewTimer(rt.approvalTaskTimeout())
	defer timer.Stop()
	select {
	case status := <-resultCh:
		return status
	case <-timer.C:
		return types.ApprovalStatusTimedOut
	case <-ctx.Done():
		return types.ApprovalStatusRejected
	}
}

// durableApprovalWait is the shared durable-mode wait used by budget, tool, and sub-agent
// approvals. It runs a single RunStep that, on first execution (cache miss), emits ev
// (built from the step's own durable token) and returns ErrStepPending immediately — it
// never blocks. The eventual status is delivered by a later durable.CompleteStep call
// (from [LocalRuntime.approve], driven by StreamHandle.Approve or, for the Run-path
// ApprovalHandler, by the Respond callback built here) and is unmarshaled directly into
// this RunStep's result; fn itself is not re-invoked to consume it (see durable-go
// step.go: CompleteStep's payload becomes the step's cached result once written).
//
// On resume, a cache hit replays the previously-approved/rejected status without emitting
// ev again; a step still Waiting resumes waiting under a fresh deadline.
// WithStepTokenTTL uses the same duration as WithStepTimeout so an HMAC token cannot
// expire (durable-go default 24h) while the SDK approval wait is still open.
func (rt *LocalRuntime) durableApprovalWait(
	ctx context.Context,
	input AgentLoopInput,
	stepID string,
	name types.ApprovalRequestName,
	buildEvent func(token string) events.AgentEvent,
	buildRequest func(token string) *types.ApprovalRequest,
) (types.ApprovalStatus, error) {
	timeout := rt.approvalTaskTimeout()
	var stepToken string
	status, err := runStep(ctx, input.stepRunner, stepID, func(stepCtx context.Context) (types.ApprovalStatus, error) {
		stepToken = input.stepRunner.StepToken(stepCtx)
		rt.publishInputEvent(stepCtx, input, buildEvent(stepToken))

		if input.ApprovalHandler != nil {
			req := buildRequest(stepToken)
			req.Respond = rt.durableApprovalRespond(stepToken)
			go func() {
				handlerCtx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				input.ApprovalHandler(handlerCtx, req)
			}()
		}
		return types.ApprovalStatusNone, durable.ErrStepPending
	}, durable.WithStepTimeout(timeout), durable.WithStepTokenTTL(timeout))
	if err != nil && errors.Is(err, context.DeadlineExceeded) && stepToken != "" {
		// fn ran (this attempt was not a replay of an already-terminal step) and then hit
		// the step deadline: waitForSignal leaves the step's disk record at
		// StepStatusWaiting (not terminal) so a *different*, still-live wait could still be
		// completed later. That is wrong for an approval we are about to treat as timed
		// out here — a later resume must not wait on it again. Self-resolve it now so a
		// resume gets an immediate cache hit with the same TimedOut outcome we return below.
		if completeErr := durable.CompleteStep(context.Background(), rt.engine, stepToken, types.ApprovalStatusTimedOut); completeErr != nil &&
			!errors.Is(completeErr, durable.ErrRunAlreadyFinished) {
			rt.logger.Warn(ctx, "local: failed to self-resolve timed-out durable approval step",
				slog.String("scope", "loop"),
				slog.String("stepID", stepID),
				slog.Any("error", completeErr))
		}
		return types.ApprovalStatusTimedOut, nil
	}
	return status, err
}

// durableApprovalRespond returns an [types.ApprovalSender] that resolves a durable
// approval step by token instead of writing to an in-memory channel — used for both the
// Run-path ApprovalHandler and (indirectly, via [LocalRuntime.approve]) StreamHandle.Approve.
func (rt *LocalRuntime) durableApprovalRespond(token string) types.ApprovalSender {
	return func(status types.ApprovalStatus) error {
		return durable.CompleteStep(context.Background(), rt.engine, token, status)
	}
}
