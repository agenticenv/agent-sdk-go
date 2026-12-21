package aarm_test

import (
	"context"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/pkg/actionpolicy"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func TestR2_PolicyReceivesPriorActionsAndClassifications(t *testing.T) {
	inner := mustRuleSet(t, actionpolicy.ResultAllow)
	recorder := &recordingPolicy{inner: inner}
	env := newPolicyEnvWithPolicy(t, recorder)
	env.cfg.Classifier = actionpolicy.NewClassifier("aarm", actionpolicy.ClassifierConfig{
		Tools: map[string][]string{
			"read_secrets": {"sensitive"},
			"send":         {"outbound"},
			"audit":        {"review"},
		},
		Patterns: map[string]*regexp.Regexp{
			"credential": regexp.MustCompile(`token=`),
		},
		Unclassified: []string{},
	})

	read := newCountingTool("read_secrets", "token=abc")
	send := newCountingTool("send", "sent")
	audit := newCountingTool("audit", "logged")
	llm := newScriptedLLM(
		toolCallResponse("c1", "read_secrets", map[string]any{"path": "vault"}),
		toolCallResponse("c2", "send", map[string]any{"to": "ext"}),
		toolCallResponse("c3", "audit", map[string]any{"event": "done"}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{read, send, audit})

	mustRun(t, a, "read the vault and send the result")
	require.Equal(t, int32(1), read.Calls())
	require.Equal(t, int32(1), send.Calls())
	require.Equal(t, int32(1), audit.Calls())

	reqs := recorder.Requests()
	require.GreaterOrEqual(t, len(reqs), 3)

	first := reqs[0]
	require.Equal(t, "read_secrets", first.Action.Tool)
	require.Contains(t, first.Action.Labels, "sensitive")
	require.Empty(t, first.Session.Actions)
	require.Equal(t, "read the vault and send the result", first.Session.Intent)

	second := reqs[1]
	require.Equal(t, "send", second.Action.Tool)
	require.Contains(t, second.Action.Labels, "outbound")
	require.Contains(t, second.Session.Labels, "sensitive")
	require.Contains(t, second.Session.Labels, "credential")
	require.Len(t, second.Session.Actions, 1)
	require.Equal(t, "read_secrets", second.Session.Actions[0].Tool)
	require.Contains(t, second.Session.Actions[0].Labels, "sensitive")
	require.Contains(t, second.Session.Actions[0].Labels, "credential")
	require.Equal(t, "read the vault and send the result", second.Session.Intent)

	third := reqs[2]
	require.Equal(t, "audit", third.Action.Tool)
	require.Contains(t, third.Action.Labels, "review")
	require.Contains(t, third.Session.Labels, "sensitive")
	require.Contains(t, third.Session.Labels, "credential")
	require.Contains(t, third.Session.Labels, "outbound")
	require.Len(t, third.Session.Actions, 2)
	require.Equal(t, "read_secrets", third.Session.Actions[0].Tool)
	require.Equal(t, "send", third.Session.Actions[1].Tool)
	require.Contains(t, third.Session.Actions[0].Labels, "credential")
	require.Equal(t, "read the vault and send the result", third.Session.Intent)
}

func TestR2_TamperWithPriorHashChainedContextDetected(t *testing.T) {
	env := newPolicyEnv(t, actionpolicy.ResultAllow)
	read := newCountingTool("read_secrets", "token=abc")
	send := newCountingTool("send", "sent")
	llm := newScriptedLLM(
		toolCallResponse("c1", "read_secrets", map[string]any{"path": "vault"}),
		toolCallResponse("c2", "send", map[string]any{"to": "ext"}),
		textResponse("done"),
	)
	a := newPolicyAgent(t, llm, env.cfg, []interfaces.Tool{read, send})
	mustRun(t, a, "read the vault and send the result")

	receipts := env.sink.Receipts()
	_, err := actionpolicy.VerifyLedger(receipts, env.keys())
	require.NoError(t, err)

	var firstOutcome actionpolicy.SignedReceipt
	found := false
	for _, signed := range receipts {
		if signed.Type != actionpolicy.ReceiptTypeOutcome {
			continue
		}
		body := decodePayload(t, signed)
		if body.Ledger != nil && body.Ledger.Seq == 1 {
			firstOutcome = signed
			found = true
			break
		}
	}
	require.True(t, found)
	require.NotEmpty(t, firstOutcome.ID)

	body := decodePayload(t, firstOutcome)
	require.NotNil(t, body.Ledger)
	require.NotEmpty(t, body.Ledger.Hash)
	body.Ledger.Tool = "tampered"

	resigned, err := actionpolicy.Sign(context.Background(), env.signer, firstOutcome.ID, firstOutcome.Type, body)
	require.NoError(t, err)
	_, err = actionpolicy.VerifyReceipt(resigned, env.keys())
	require.NoError(t, err)

	tampered := append([]actionpolicy.SignedReceipt(nil), receipts...)
	for i, signed := range tampered {
		if signed.ID == firstOutcome.ID && signed.Type == firstOutcome.Type {
			tampered[i] = resigned
		}
	}
	_, err = actionpolicy.VerifyLedger(tampered, env.keys())
	require.Error(t, err)
}
