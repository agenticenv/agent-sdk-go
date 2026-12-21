package aarm_test

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	agentlocal "github.com/agenticenv/agent-sdk-go/pkg/agent/runtime/local"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
	"github.com/agenticenv/agent-sdk-go/pkg/logger"
)

const (
	testKeyID   = "aarm-test-key"
	testAgentID = "aarm-agent"
	testPolicy  = "aarm"
)

// scriptedLLM returns a fixed sequence of model responses.
type scriptedLLM struct {
	mu        sync.Mutex
	responses []*interfaces.LLMResponse
	call      int
}

func newScriptedLLM(responses ...*interfaces.LLMResponse) *scriptedLLM {
	return &scriptedLLM{responses: responses}
}

func (s *scriptedLLM) Generate(_ context.Context, _ *interfaces.LLMRequest) (*interfaces.LLMResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.call
	s.call++
	if i < len(s.responses) {
		return s.responses[i], nil
	}
	return &interfaces.LLMResponse{Content: "done"}, nil
}

func (s *scriptedLLM) GenerateStream(context.Context, *interfaces.LLMRequest) (interfaces.LLMStream, error) {
	return nil, errStreamUnsupported
}

func (s *scriptedLLM) GetModel() string                    { return "aarm-scripted" }
func (s *scriptedLLM) GetProvider() interfaces.LLMProvider { return "aarm" }
func (s *scriptedLLM) IsStreamSupported() bool             { return false }

var errStreamUnsupported = errString("aarm-tests: stream is not supported")

type errString string

func (e errString) Error() string { return string(e) }

func toolCallResponse(id, name string, args map[string]any) *interfaces.LLMResponse {
	return &interfaces.LLMResponse{
		ToolCalls: []*interfaces.ToolCall{{ToolCallID: id, ToolName: name, Args: args}},
	}
}

func textResponse(content string) *interfaces.LLMResponse {
	return &interfaces.LLMResponse{Content: content}
}

// countingTool records whether Execute ran and with which arguments.
type countingTool struct {
	name   string
	result any
	calls  atomic.Int32
	mu     sync.Mutex
	args   map[string]any
}

func newCountingTool(name string, result any) *countingTool {
	return &countingTool{name: name, result: result}
}

func (t *countingTool) Name() string        { return t.name }
func (t *countingTool) DisplayName() string { return t.name }
func (t *countingTool) Description() string { return "aarm counting tool" }
func (t *countingTool) Parameters() interfaces.JSONSchema {
	return interfaces.JSONSchema{"type": "object"}
}

func (t *countingTool) Execute(_ context.Context, args map[string]any) (any, error) {
	t.calls.Add(1)
	t.mu.Lock()
	t.args = args
	t.mu.Unlock()
	return t.result, nil
}

func (t *countingTool) Calls() int32 { return t.calls.Load() }

func (t *countingTool) LastArgs() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.args
}

// policyEnv holds a signed action policy and the receipts it writes.
type policyEnv struct {
	pub    ed25519.PublicKey
	signer actionpolicy.Signer
	sink   *actionpolicy.MemorySink
	policy actionpolicy.Policy
	cfg    actionpolicy.Config
}

func newPolicyEnv(t *testing.T, def actionpolicy.Result, rules ...actionpolicy.Rule) *policyEnv {
	t.Helper()
	return newPolicyEnvWithPolicy(t, mustRuleSet(t, def, rules...))
}

func newPolicyEnvWithPolicy(t *testing.T, policy actionpolicy.Policy) *policyEnv {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer(testKeyID, priv)
	require.NoError(t, err)
	sink := actionpolicy.NewMemorySink()
	cfg := actionpolicy.Config{
		Policy:  policy,
		AgentID: testAgentID,
		Signer:  signer,
		Sink:    sink,
	}
	return &policyEnv{pub: pub, signer: signer, sink: sink, policy: policy, cfg: cfg}
}

func mustRuleSet(t *testing.T, def actionpolicy.Result, rules ...actionpolicy.Rule) actionpolicy.Policy {
	t.Helper()
	policy, err := actionpolicy.NewRuleSet(testPolicy, "1", def, rules...)
	require.NoError(t, err)
	return policy
}

func (e *policyEnv) keys() actionpolicy.KeyResolver {
	return actionpolicy.StaticKeys(map[string]crypto.PublicKey{testKeyID: e.pub})
}

func newPolicyAgent(t *testing.T, llm interfaces.LLMClient, cfg actionpolicy.Config, tools []interfaces.Tool, extra ...agent.Option) *agent.Agent {
	t.Helper()
	opts := []agent.Option{
		agent.WithName(agentName(t)),
		agent.WithLLMClient(llm),
		agent.WithTools(tools...),
		agent.WithActionPolicy(cfg),
		agent.WithToolApprovalPolicy(agent.AutoToolApprovalPolicy()),
		agent.WithMaxIterations(6),
		agent.WithTimeout(45 * time.Second),
		agent.WithApprovalTimeout(10 * time.Second),
		agent.WithLogger(logger.NoopLogger()),
		agentlocal.WithLocalConfig(&agentlocal.LocalConfig{Durability: agentlocal.DurabilityOff()}),
	}
	opts = append(opts, extra...)
	a, err := agent.NewAgent(opts...)
	require.NoError(t, err)
	t.Cleanup(a.Close)
	return a
}

func runAgent(t *testing.T, a *agent.Agent, prompt string, ctx context.Context) (*agent.AgentRunResult, error) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := a.Run(ctx, prompt, nil)
	if err != nil {
		return nil, err
	}
	return run.Get(ctx)
}

func runAgentAs(t *testing.T, a *agent.Agent, prompt string, requester actionpolicy.Requester) (*agent.AgentRunResult, error) {
	t.Helper()
	return runAgent(t, a, prompt, actionpolicy.WithRequester(context.Background(), requester))
}

func mustRunAs(t *testing.T, a *agent.Agent, prompt string, requester actionpolicy.Requester) *agent.AgentRunResult {
	t.Helper()
	result, err := runAgentAs(t, a, prompt, requester)
	require.NoError(t, err)
	return result
}

func agentName(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, r := range t.Name() {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "aarm"
	}
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

type decodedReceipt struct {
	signed actionpolicy.SignedReceipt
	body   actionpolicy.Receipt
}

func decodeReceipts(t *testing.T, env *policyEnv) []decodedReceipt {
	t.Helper()
	var out []decodedReceipt
	for _, signed := range env.sink.Receipts() {
		body, err := actionpolicy.VerifyReceipt(signed, env.keys())
		require.NoError(t, err)
		out = append(out, decodedReceipt{signed: signed, body: *body})
	}
	return out
}

func receiptsOfType(receipts []decodedReceipt, typ string) []decodedReceipt {
	var out []decodedReceipt
	for _, r := range receipts {
		if r.signed.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

func decodePayload(t *testing.T, signed actionpolicy.SignedReceipt) actionpolicy.Receipt {
	t.Helper()
	var body actionpolicy.Receipt
	require.NoError(t, json.Unmarshal(signed.Payload, &body))
	return body
}

func mustRun(t *testing.T, a *agent.Agent, prompt string) *agent.AgentRunResult {
	t.Helper()
	result, err := runAgent(t, a, prompt, nil)
	require.NoError(t, err)
	return result
}

func classifierFor(tools map[string][]string) actionpolicy.Classifier {
	return actionpolicy.NewClassifier("aarm", actionpolicy.ClassifierConfig{
		Tools:        tools,
		Unclassified: []string{},
	})
}

// recordingPolicy records every Evaluate request, then delegates to inner.
type recordingPolicy struct {
	inner actionpolicy.Policy
	mu    sync.Mutex
	reqs  []actionpolicy.Request
}

func (p *recordingPolicy) ID() string      { return p.inner.ID() }
func (p *recordingPolicy) Version() string { return p.inner.Version() }
func (p *recordingPolicy) Hash() string    { return p.inner.Hash() }

func (p *recordingPolicy) Evaluate(ctx context.Context, req actionpolicy.Request) (actionpolicy.Decision, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return p.inner.Evaluate(ctx, req)
}

func (p *recordingPolicy) Requests() []actionpolicy.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]actionpolicy.Request, len(p.reqs))
	copy(out, p.reqs)
	return out
}

// staticPolicy is a custom Policy used for fail-closed checks.
type staticPolicy struct {
	id, version, hash string
	eval              func(context.Context, actionpolicy.Request) (actionpolicy.Decision, error)
}

func (p staticPolicy) ID() string      { return p.id }
func (p staticPolicy) Version() string { return p.version }
func (p staticPolicy) Hash() string    { return p.hash }

func (p staticPolicy) Evaluate(ctx context.Context, req actionpolicy.Request) (actionpolicy.Decision, error) {
	return p.eval(ctx, req)
}

func errorPolicy() staticPolicy {
	return staticPolicy{
		id: "aarm-error", version: "1", hash: actionpolicy.DigestText("aarm-error"),
		eval: func(context.Context, actionpolicy.Request) (actionpolicy.Decision, error) {
			return actionpolicy.Decision{}, errors.New("policy engine unavailable")
		},
	}
}

func timeoutPolicy() staticPolicy {
	return staticPolicy{
		id: "aarm-timeout", version: "1", hash: actionpolicy.DigestText("aarm-timeout"),
		eval: func(ctx context.Context, _ actionpolicy.Request) (actionpolicy.Decision, error) {
			<-ctx.Done()
			return actionpolicy.Decision{}, ctx.Err()
		},
	}
}

type errorSink struct{}

func (errorSink) Write(context.Context, actionpolicy.SignedReceipt) error {
	return errors.New("receipt sink unavailable")
}

func resolveDeferral(req *agent.ApprovalRequest, status agent.ApprovalStatus) error {
	if req.Resolve == nil {
		return errors.New("aarm-tests: deferral resolve is missing")
	}
	return req.Resolve(agent.ActionResolution{
		Status: status,
		Method: actionpolicy.MethodHuman,
	})
}

func respondApproval(req *agent.ApprovalRequest, status agent.ApprovalStatus) error {
	if req.Respond == nil {
		return errors.New("aarm-tests: approval respond is missing")
	}
	return req.Respond(status)
}

func subAgentToolName(childName string) string {
	return "subagent_" + childName
}

var testRequester = actionpolicy.Requester{
	Principal: "alice",
	Service:   "payments",
	Roles:     []string{"operator"},
	Scopes:    []string{"refund:write"},
	Verified:  true,
}

// TestHarness_AllowRunsAndSignsReceipts checks that the shared harness can run
// an allowed tool call and verify the signed receipts. Requirement tests live
// in the rN_*.go files.
func TestHarness_AllowRunsAndSignsReceipts(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow)
	tool := newCountingTool("echo", "ok")
	llm := newScriptedLLM(
		toolCallResponse("c1", "echo", map[string]any{"message": "hi"}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{tool})

	result, err := runAgent(t, a, "echo hi", nil)
	require.NoError(t, err)
	require.Equal(t, "done", result.Content)
	require.Equal(t, int32(1), tool.Calls())

	receipts := decodeReceipts(t, env)
	decisions := receiptsOfType(receipts, actionpolicy.ReceiptTypeDecision)
	outcomes := receiptsOfType(receipts, actionpolicy.ReceiptTypeOutcome)
	require.Len(t, decisions, 1)
	require.Len(t, outcomes, 1)
	require.Equal(t, actionpolicy.ResultAllow, decisions[0].body.Decision.Result)
	require.Equal(t, actionpolicy.OutcomeExecuted, outcomes[0].body.Outcome.Status)

	_, err = actionpolicy.VerifyLedger(env.sink.Receipts(), env.keys())
	require.NoError(t, err)

	raw := decodePayload(t, decisions[0].signed)
	require.Equal(t, decisions[0].body.Decision.PolicyHash, raw.Decision.PolicyHash)
}
