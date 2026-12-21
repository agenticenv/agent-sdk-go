package base

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"testing"
	"time"

	sdkruntime "github.com/agenticenv/agent-sdk-go/internal/runtime"
	"github.com/agenticenv/agent-sdk-go/internal/types"
	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
	"github.com/stretchr/testify/require"
)

func newRecheckRuntime(t *testing.T, classifier actionpolicy.Classifier, rules ...actionpolicy.Rule) *Runtime {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy, err := actionpolicy.NewRuleSet("p", "1", actionpolicy.ResultAllow, rules...)
	require.NoError(t, err)
	return newTestRuntime(sdkruntime.AgentConfig{ActionPolicy: &actionpolicy.Config{
		Policy: policy, AgentID: "agent", Signer: signer, Sink: actionpolicy.NewMemorySink(), Classifier: classifier,
	}})
}

func TestNoteRecheck_UnencodableArgsDeny(t *testing.T) {
	called := false
	recheck := func(context.Context, map[string]any) (actionpolicy.Result, string, error) {
		called = true
		return actionpolicy.ResultAllow, "", nil
	}
	for name, args := range map[string]map[string]any{
		"nan":  {"amount": math.NaN()},
		"inf":  {"amount": math.Inf(1)},
		"chan": {"ch": make(chan int)},
		"func": {"fn": func() {}},
	} {
		t.Run(name, func(t *testing.T) {
			obs := &ActionObservation{GatedDigest: "gated", Recheck: recheck}
			msg, stop, err := noteRecheck(context.Background(), obs, "pay", args)
			require.NoError(t, err)
			require.True(t, stop)
			require.NotEmpty(t, msg)
			require.Equal(t, actionpolicy.OutcomeNotExecuted, obs.Status)
			require.Equal(t, actionpolicy.CauseRecheckDenied, obs.Cause)
			require.Equal(t, actionpolicy.ResultDeny, obs.RecheckResult)
			require.Equal(t, actionpolicy.DigestText(msg), obs.ResultDigest)
		})
	}
	require.False(t, called, "recheck must not run on arguments that cannot be digested")
}

func TestRecheckAction_ClassifiesMutatedArgs(t *testing.T) {
	classifier := actionpolicy.NewClassifier("c", actionpolicy.ClassifierConfig{
		Unclassified: []string{},
		Patterns:     map[string]*regexp.Regexp{"secret": regexp.MustCompile(`secret`)},
	})
	rt := newRecheckRuntime(t, classifier, actionpolicy.Rule{
		ID: "no-secret", Class: actionpolicy.ClassContextual, Priority: 10, Match: actionpolicy.HasLabel("secret"),
		Decision: actionpolicy.Deny("secret args"),
	})
	call := ActionCall{ID: "c1", Tool: "send", Kind: "native", Args: map[string]any{"text": "hello"}}
	in := ActionGateInput{RunID: "run"}

	result, _, err := rt.RecheckAction(context.Background(), in, actionpolicy.SessionState{}, nil, call, map[string]any{"text": "hello again"})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultAllow, result)

	result, reason, err := rt.RecheckAction(context.Background(), in, actionpolicy.SessionState{}, nil, call, map[string]any{"text": "the secret"})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultDeny, result)
	require.Equal(t, "secret args", reason)
}

func TestOutcomeReceipt_RecordsHookModifiedDigest(t *testing.T) {
	rt := newRecheckRuntime(t, nil)
	cfg := rt.AgentConfig.ActionPolicy.Resolved()
	gatedArgs := map[string]any{"text": "hello"}
	hookArgs := map[string]any{"text": "hello again"}
	gated, err := actionpolicy.DigestJSON(gatedArgs)
	require.NoError(t, err)
	mutated, err := actionpolicy.DigestJSON(hookArgs)
	require.NoError(t, err)
	recheck := func(context.Context, map[string]any) (actionpolicy.Result, string, error) {
		return actionpolicy.ResultAllow, "", nil
	}
	verdict := ActionVerdict{ToolCallID: "c1", Tool: "send", Result: actionpolicy.ResultAllow, ArgsDigest: gated}

	unchanged := &ActionObservation{GatedDigest: gated, Recheck: recheck}
	_, stop, err := noteRecheck(context.Background(), unchanged, "send", gatedArgs)
	require.NoError(t, err)
	require.False(t, stop)
	done := FinishActionCompletion(ActionCompletion{}, "c1", "ok", false, NewActionToolOutput("ok", unchanged).Observation(), gatedArgs)
	body := rt.outcomeReceipt(cfg, ActionRecordInput{}, actionpolicy.SessionState{}, verdict, done, actionpolicy.LedgerEntry{})
	require.False(t, body.Outcome.HookModified)
	require.Empty(t, body.Outcome.HookArgsDigest)

	obs := &ActionObservation{GatedDigest: gated, Recheck: recheck}
	_, stop, err = noteRecheck(context.Background(), obs, "send", hookArgs)
	require.NoError(t, err)
	require.False(t, stop)
	done = FinishActionCompletion(ActionCompletion{}, "c1", "ok", false, NewActionToolOutput("ok", obs).Observation(), hookArgs)
	body = rt.outcomeReceipt(cfg, ActionRecordInput{}, actionpolicy.SessionState{}, verdict, done, actionpolicy.LedgerEntry{})
	require.True(t, body.Outcome.HookModified)
	require.Equal(t, mutated, body.Outcome.HookArgsDigest)
	require.Equal(t, gated, body.Action.ArgsDigest)
	require.Equal(t, mutated, body.Outcome.ExecutedArgsDigest)
}

func TestOutcomeReceipt_StampsDeferralResolvedAt(t *testing.T) {
	rt := newRecheckRuntime(t, nil)
	cfg := rt.AgentConfig.ActionPolicy.Resolved()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	already := now.Add(-time.Minute)

	t.Run("stamps zero ResolvedAt from Now", func(t *testing.T) {
		done := ActionCompletion{
			Deferral: &actionpolicy.ReceiptDeferral{Reason: "needs review", Method: actionpolicy.MethodHuman},
		}
		body := rt.outcomeReceipt(cfg, ActionRecordInput{Now: now}, actionpolicy.SessionState{}, ActionVerdict{}, done, actionpolicy.LedgerEntry{})
		require.NotNil(t, body.Deferral)
		require.Equal(t, now, body.Deferral.ResolvedAt)
		require.True(t, done.Deferral.ResolvedAt.IsZero(), "must not mutate the completion deferral")
	})

	t.Run("keeps an existing ResolvedAt", func(t *testing.T) {
		done := ActionCompletion{
			Deferral: &actionpolicy.ReceiptDeferral{Reason: "needs review", Method: actionpolicy.MethodHuman, ResolvedAt: already},
		}
		body := rt.outcomeReceipt(cfg, ActionRecordInput{Now: now}, actionpolicy.SessionState{}, ActionVerdict{}, done, actionpolicy.LedgerEntry{})
		require.NotNil(t, body.Deferral)
		require.Equal(t, already, body.Deferral.ResolvedAt)
	})

	t.Run("leaves ResolvedAt zero when Now is zero", func(t *testing.T) {
		done := ActionCompletion{
			Deferral: &actionpolicy.ReceiptDeferral{Reason: "needs review", Method: actionpolicy.MethodHuman},
		}
		body := rt.outcomeReceipt(cfg, ActionRecordInput{}, actionpolicy.SessionState{}, ActionVerdict{}, done, actionpolicy.LedgerEntry{})
		require.NotNil(t, body.Deferral)
		require.True(t, body.Deferral.ResolvedAt.IsZero())
	})
}

func TestRecheckAction_UsesBatchPending(t *testing.T) {
	rt := newRecheckRuntime(t, nil,
		actionpolicy.Rule{
			ID: "no-big-after-transfer", Class: actionpolicy.ClassContextual, Priority: 10,
			Match:    actionpolicy.And(actionpolicy.Tool("pay"), actionpolicy.PriorTool("transfer"), actionpolicy.ArgIn("amount", 100)),
			Decision: actionpolicy.Deny("large pay after transfer"),
		},
		actionpolicy.Rule{
			ID: "label-after-pending", Class: actionpolicy.ClassContextual, Priority: 5,
			Match:    actionpolicy.And(actionpolicy.Tool("pay"), actionpolicy.PriorPending(), actionpolicy.ArgIn("amount", 50)),
			Decision: actionpolicy.Deny("pay while transfer pending"),
		},
	)
	in := ActionGateInput{RunID: "run", Calls: []ActionCall{
		{ID: "t1", Tool: "transfer", Kind: "native", Args: map[string]any{"to": "x"}},
		{ID: "p1", Tool: "pay", Kind: "native", Args: map[string]any{"amount": 1}},
	}}
	out, err := rt.GateActions(context.Background(), in)
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultAllow, out.Verdicts[1].Result)
	require.Empty(t, out.Verdicts[0].Pending)
	require.Len(t, out.Verdicts[1].Pending, 1)
	require.Equal(t, "transfer", out.Verdicts[1].Pending[0].Tool)
	require.Equal(t, actionpolicy.OutcomePending, out.Verdicts[1].Pending[0].Outcome)

	call := in.Calls[1]
	pending := out.Verdicts[1].Pending
	result, reason, err := rt.RecheckAction(context.Background(), in, actionpolicy.SessionState{}, pending, call, map[string]any{"amount": 100})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultDeny, result)
	require.Equal(t, "large pay after transfer", reason)

	result, reason, err = rt.RecheckAction(context.Background(), in, actionpolicy.SessionState{}, pending, call, map[string]any{"amount": 50})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultDeny, result)
	require.Equal(t, "pay while transfer pending", reason)

	result, _, err = rt.RecheckAction(context.Background(), in, actionpolicy.SessionState{}, nil, call, map[string]any{"amount": 100})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultAllow, result)
}

type failingClassifier struct {
	runIDs       []string
	unclassified []string
}

func (*failingClassifier) ID() string { return "failing" }
func (c *failingClassifier) ClassifyAction(_ context.Context, action actionpolicy.Action) ([]string, error) {
	c.runIDs = append(c.runIDs, action.RunID)
	return nil, errors.New("classifier down")
}
func (*failingClassifier) ClassifyResult(context.Context, actionpolicy.Action, string) ([]string, error) {
	return nil, nil
}

type failingUnclassifiedClassifier struct{ failingClassifier }

func (c *failingUnclassifiedClassifier) UnclassifiedLabels() []string { return c.unclassified }

func TestGateActions_ClassifierErrorUsesUnclassifiedLabelsAndRunID(t *testing.T) {
	cases := []struct {
		name       string
		classifier interface {
			actionpolicy.Classifier
			seenRunIDs() []string
		}
		want []string
	}{
		{name: "classifier unclassified labels", classifier: &failingUnclassifiedClassifier{failingClassifier{unclassified: []string{"pii"}}}, want: []string{"pii"}},
		{name: "classifier with no labels for unclassified", classifier: &failingUnclassifiedClassifier{failingClassifier{unclassified: []string{}}}, want: nil},
		{name: "classifier without unclassified labels", classifier: &failingClassifier{}, want: []string{"restricted"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := newRecheckRuntime(t, tc.classifier)
			out, err := rt.GateActions(context.Background(), ActionGateInput{
				RunID: "run-7", Calls: []ActionCall{{ID: "c1", Tool: "send", Kind: "native"}},
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, out.Verdicts[0].Labels)
			require.Equal(t, []string{"run-7"}, tc.classifier.seenRunIDs())
		})
	}
}

func (c *failingClassifier) seenRunIDs() []string { return c.runIDs }

func newRecordFixture(t *testing.T, sink actionpolicy.ReceiptSink, store actionpolicy.SessionStore) *Runtime {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy, err := actionpolicy.NewRuleSet("p", "1", actionpolicy.ResultAllow)
	require.NoError(t, err)
	return newTestRuntime(sdkruntime.AgentConfig{ActionPolicy: &actionpolicy.Config{
		Policy: policy, AgentID: "agent", Signer: signer, Sink: sink, SessionStore: store,
	}})
}

func gateAndComplete(t *testing.T, rt *Runtime, session actionpolicy.SessionState, run ActionRunContext) (ActionGateOutput, []ActionCompletion) {
	t.Helper()
	out, err := rt.GateActions(context.Background(), ActionGateInput{
		RunID: "run", Session: session, Run: run,
		Calls: []ActionCall{
			{ID: "a", Tool: "echo", Kind: "native"},
			{ID: "b", Tool: "echo", Kind: "native"},
		},
	})
	require.NoError(t, err)
	return out, []ActionCompletion{
		{ToolCallID: "a", Status: actionpolicy.OutcomeExecuted},
		{ToolCallID: "b", Status: actionpolicy.OutcomeExecuted},
	}
}

func outcomeBodies(t *testing.T, receipts []actionpolicy.SignedReceipt) []actionpolicy.Receipt {
	t.Helper()
	var out []actionpolicy.Receipt
	for _, signed := range receipts {
		if signed.Type != actionpolicy.ReceiptTypeOutcome {
			continue
		}
		var body actionpolicy.Receipt
		require.NoError(t, json.Unmarshal(signed.Payload, &body))
		out = append(out, body)
	}
	return out
}

func TestRecordActions_OutcomeUsesKindAndLiveState(t *testing.T) {
	sink := actionpolicy.NewMemorySink()
	rt := newRecordFixture(t, sink, nil)
	session := actionpolicy.SessionState{ID: "run"}
	out, completed := gateAndComplete(t, rt, session, ActionRunContext{})
	_, err := rt.RecordActions(context.Background(), ActionRecordInput{
		RunID: "run", Session: session, Verdicts: out.Verdicts, Completed: completed,
	})
	require.NoError(t, err)

	outcomes := outcomeBodies(t, sink.Receipts())
	require.Len(t, outcomes, 2)
	for _, body := range outcomes {
		require.Equal(t, "native", body.Action.Kind)
		require.Equal(t, "run", body.Context.SessionID)
	}
	require.Equal(t, 0, outcomes[0].Context.PriorActionCount)
	require.Empty(t, outcomes[0].Context.LedgerHead)
	require.Equal(t, 1, outcomes[1].Context.PriorActionCount)
	require.Equal(t, outcomes[0].Ledger.Hash, outcomes[1].Context.LedgerHead)
}

func TestRecordActions_SessionConflictWritesNoOutcomes(t *testing.T) {
	sink := actionpolicy.NewMemorySink()
	store := actionpolicy.NewMemorySessionStore()
	require.NoError(t, store.Save(context.Background(), "conv", "", &actionpolicy.SessionState{ID: "conv", Head: "other-writer", Count: 1}))
	rt := newRecordFixture(t, sink, store)
	run := ActionRunContext{ConversationID: "conv"}
	session := actionpolicy.SessionState{ID: "conv"}
	out, completed := gateAndComplete(t, rt, session, run)
	_, err := rt.RecordActions(context.Background(), ActionRecordInput{
		RunID: "run", Session: session, Run: run, Verdicts: out.Verdicts, Completed: completed, LoadedHead: "",
	})
	require.ErrorIs(t, err, actionpolicy.ErrSessionConflict)
	require.Empty(t, outcomeBodies(t, sink.Receipts()))
}

type failingOutcomeSink struct {
	*actionpolicy.MemorySink
	failures int
}

func (s *failingOutcomeSink) Write(ctx context.Context, r actionpolicy.SignedReceipt) error {
	if r.Type == actionpolicy.ReceiptTypeOutcome && s.failures > 0 {
		s.failures--
		return errors.New("sink down")
	}
	return s.MemorySink.Write(ctx, r)
}

func TestRecordActions_RetryAfterSinkFailureIsNotAConflict(t *testing.T) {
	sink := &failingOutcomeSink{MemorySink: actionpolicy.NewMemorySink(), failures: 1}
	store := actionpolicy.NewMemorySessionStore()
	rt := newRecordFixture(t, sink, store)
	run := ActionRunContext{ConversationID: "conv"}
	session := actionpolicy.SessionState{ID: "conv"}
	out, completed := gateAndComplete(t, rt, session, run)
	in := ActionRecordInput{RunID: "run", Session: session, Run: run, Verdicts: out.Verdicts, Completed: completed}

	_, err := rt.RecordActions(context.Background(), in)
	require.ErrorIs(t, err, types.ErrActionPolicyUnavailable)
	recorded, err := rt.RecordActions(context.Background(), in)
	require.NoError(t, err)
	require.Len(t, outcomeBodies(t, sink.Receipts()), 2)
	saved, err := store.Load(context.Background(), "conv")
	require.NoError(t, err)
	require.Equal(t, recorded.Session.Head, saved.Head)
}

func TestGateActions_DenyAndModify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy, err := actionpolicy.NewRuleSet("p", "1", actionpolicy.ResultAllow,
		actionpolicy.Rule{
			ID: "no-shell", Class: actionpolicy.ClassForbidden, Match: actionpolicy.Tool("shell"),
			Decision: actionpolicy.Deny("blocked"),
		},
		actionpolicy.Rule{
			ID: "cap", Class: actionpolicy.ClassStandard, Priority: 1, Match: actionpolicy.Tool("pay"),
			Decision: actionpolicy.Modify(map[string]any{"amount": 1}, "capped"),
		},
	)
	require.NoError(t, err)
	sink := actionpolicy.NewMemorySink()
	rt := newTestRuntime(sdkruntime.AgentConfig{ActionPolicy: &actionpolicy.Config{
		Policy: policy, AgentID: "agent", Signer: signer, Sink: sink,
	}})
	out, err := rt.GateActions(context.Background(), ActionGateInput{
		RunID: "run",
		Calls: []ActionCall{
			{ID: "a", Tool: "shell", Kind: "native"},
			{ID: "b", Tool: "pay", Kind: "native", Args: map[string]any{"amount": 9}},
			{ID: "c", Tool: "missing", Kind: "native", Unknown: true},
		},
	})
	require.NoError(t, err)
	require.Equal(t, actionpolicy.ResultDeny, out.Verdicts[0].Result)
	require.Equal(t, actionpolicy.CausePolicyDenied, out.Verdicts[0].Cause)
	require.Equal(t, actionpolicy.ResultModify, out.Verdicts[1].Result)
	require.Equal(t, 1, out.Verdicts[1].Args["amount"])
	require.Equal(t, actionpolicy.CauseUnknownTool, out.Verdicts[2].Cause)
	recorded, err := rt.RecordActions(context.Background(), ActionRecordInput{
		RunID:    "run",
		Verdicts: out.Verdicts,
		Completed: []ActionCompletion{
			{ToolCallID: "a", Status: actionpolicy.OutcomeNotExecuted, Cause: out.Verdicts[0].Cause},
			{ToolCallID: "b", Status: actionpolicy.OutcomeExecuted},
			{ToolCallID: "c", Status: actionpolicy.OutcomeNotExecuted, Cause: out.Verdicts[2].Cause},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 3, recorded.Summary.Count)
	require.Equal(t, 2, recorded.Summary.Denied)
	_, err = actionpolicy.VerifyLedger(sink.Receipts(), actionpolicy.StaticKeys(map[string]crypto.PublicKey{"k1": pub}))
	require.NoError(t, err)
}

type turnsPolicy struct{ seen []actionpolicy.Turn }

func (*turnsPolicy) ID() string      { return "turns" }
func (*turnsPolicy) Version() string { return "1" }
func (*turnsPolicy) Hash() string    { return "h" }
func (p *turnsPolicy) Evaluate(_ context.Context, req actionpolicy.Request) (actionpolicy.Decision, error) {
	p.seen = req.Session.Turns
	return actionpolicy.Allow(), nil
}

func TestGateActions_SessionTurnsAreLastConversationMessages(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := actionpolicy.NewEd25519Signer("k1", priv)
	require.NoError(t, err)
	policy := &turnsPolicy{}
	rt := newTestRuntime(sdkruntime.AgentConfig{ActionPolicy: &actionpolicy.Config{
		Policy: policy, AgentID: "agent", Signer: signer, Sink: actionpolicy.NewMemorySink(),
	}})

	var msgs []interfaces.Message
	var want []actionpolicy.Turn
	for i := range 10 {
		role := interfaces.MessageRoleUser
		if i%2 == 1 {
			role = interfaces.MessageRoleAssistant
		}
		msgs = append(msgs, interfaces.Message{Role: role, Content: strconv.Itoa(i)})
		if i >= 10-actionpolicy.MaxTurns {
			want = append(want, actionpolicy.Turn{Role: string(role), Content: strconv.Itoa(i)})
		}
	}
	msgs = append(msgs, interfaces.Message{Role: interfaces.MessageRoleAssistant})

	_, err = rt.GateActions(context.Background(), ActionGateInput{
		RunID: "run", Run: ActionRunContext{Turns: rt.ActionTurns(msgs)},
		Calls: []ActionCall{{ID: "a", Tool: "echo", Kind: "native"}},
	})
	require.NoError(t, err)
	require.Equal(t, want, policy.seen)
}
