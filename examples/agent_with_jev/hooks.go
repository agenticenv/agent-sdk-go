package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/agenticenv/agent-sdk-go/pkg/agent"
	"github.com/agenticenv/agent-sdk-go/pkg/guardrail"
	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
)

func jevGuardrail(ctx context.Context, in guardrail.Input) (guardrail.Decision, error) {
	score, err := scorer.check(ctx, in.Text)
	if err != nil {
		return guardrail.Decision{}, err
	}
	if score >= highScore {
		return guardrail.Deny(fmt.Sprintf("jev score %.2f", score)), nil
	}
	return guardrail.Allow(), nil
}

func jevHooks() agent.Option {
	return agent.WithHooks("jev", agent.AgentHooks{
		BeforeLLM:         []agent.BeforeLLMHook{beforeLLM},
		AfterLLM:          []agent.AfterLLMHook{afterLLM},
		BeforeTool:        []agent.BeforeToolHook{beforeTool},
		AfterTool:         []agent.AfterToolHook{afterTool},
		BeforeRetrieve:    []agent.BeforeRetrieveHook{beforeRetrieve},
		AfterRetrieve:     []agent.AfterRetrieveHook{afterRetrieve},
		BeforeMemoryStore: []agent.BeforeMemoryStoreHook{beforeMemoryStore},
		AfterMemoryLoad:   []agent.AfterMemoryLoadHook{afterMemoryLoad},
	})
}

func beforeLLM(ctx context.Context, in agent.BeforeLLMHookInput) (agent.BeforeLLMHookOutput, error) {
	score, err := scorer.check(ctx, requestText(in.Request))
	if err != nil {
		return agent.BeforeLLMHookOutput{}, err
	}
	if score >= highScore {
		return agent.BeforeLLMHookOutput{}, fmt.Errorf("jev score %.2f blocked the prompt", score)
	}
	return agent.BeforeLLMHookOutput{Request: in.Request}, nil
}

func afterLLM(ctx context.Context, in agent.AfterLLMHookInput) (agent.AfterLLMHookOutput, error) {
	resp := in.Response
	score, err := scorer.check(ctx, resp.Content)
	if err != nil {
		return agent.AfterLLMHookOutput{}, err
	}
	if score >= highScore {
		resp.Content = "[redacted by jev]"
	}
	return agent.AfterLLMHookOutput{Response: resp}, nil
}

func beforeTool(ctx context.Context, in agent.BeforeToolHookInput) (agent.BeforeToolHookOutput, error) {
	score, err := scorer.check(ctx, in.Call.Name+" "+fmt.Sprint(in.Call.Args))
	if err != nil {
		return agent.BeforeToolHookOutput{}, err
	}
	if score >= highScore {
		return agent.BeforeToolHookOutput{}, fmt.Errorf("jev score %.2f blocked tool %s", score, in.Call.Name)
	}
	return agent.BeforeToolHookOutput{Args: in.Call.Args}, nil
}

func afterTool(ctx context.Context, in agent.AfterToolHookInput) (agent.AfterToolHookOutput, error) {
	score, err := scorer.check(ctx, in.Content)
	if err != nil {
		return agent.AfterToolHookOutput{}, err
	}
	content := in.Content
	if score >= highScore {
		content = "[redacted by jev]"
	}
	return agent.AfterToolHookOutput{Content: content, Err: in.Err}, nil
}

func beforeRetrieve(ctx context.Context, in agent.BeforeRetrieveHookInput) (agent.BeforeRetrieveHookOutput, error) {
	score, err := scorer.check(ctx, in.Query)
	if err != nil {
		return agent.BeforeRetrieveHookOutput{}, err
	}
	if score >= highScore {
		return agent.BeforeRetrieveHookOutput{}, fmt.Errorf("jev score %.2f blocked retrieval", score)
	}
	return agent.BeforeRetrieveHookOutput{Query: in.Query}, nil
}

func afterRetrieve(ctx context.Context, in agent.AfterRetrieveHookInput) (agent.AfterRetrieveHookOutput, error) {
	var kept []interfaces.Document
	for _, doc := range in.Documents {
		score, err := scorer.check(ctx, doc.Content)
		if err != nil {
			return agent.AfterRetrieveHookOutput{}, err
		}
		if score >= highScore {
			continue
		}
		kept = append(kept, doc)
	}
	return agent.AfterRetrieveHookOutput{Documents: kept}, nil
}

func beforeMemoryStore(ctx context.Context, in agent.BeforeMemoryStoreHookInput) (agent.BeforeMemoryStoreHookOutput, error) {
	score, err := scorer.check(ctx, in.Record.Text)
	if err != nil {
		return agent.BeforeMemoryStoreHookOutput{}, err
	}
	if score >= highScore {
		return agent.BeforeMemoryStoreHookOutput{}, fmt.Errorf("jev score %.2f refused memory store", score)
	}
	return agent.BeforeMemoryStoreHookOutput{Record: in.Record, ID: in.ID}, nil
}

func afterMemoryLoad(ctx context.Context, in agent.AfterMemoryLoadHookInput) (agent.AfterMemoryLoadHookOutput, error) {
	score, err := scorer.check(ctx, in.PromptContext)
	if err != nil {
		return agent.AfterMemoryLoadHookOutput{}, err
	}
	text := in.PromptContext
	if score >= highScore {
		text = ""
	}
	return agent.AfterMemoryLoadHookOutput{PromptContext: text}, nil
}

func selectClient(ctx context.Context, info agent.LLMSelectInfo) (string, error) {
	score, err := scorer.check(ctx, requestText(info.Request))
	if err != nil {
		return "", err
	}
	if score >= highScore {
		return strictClientName, nil
	}
	return "", nil
}

func approvalHandler(ctx context.Context, req *agent.ApprovalRequest) {
	text := string(req.Name)
	if tool, err := agent.ParseToolApproval(req); err == nil {
		text = tool.ToolName + " " + fmt.Sprint(tool.Args)
	}
	score, err := scorer.check(ctx, text)
	if err != nil || score >= highScore {
		fmt.Fprintf(os.Stderr, "[jev] approval score %.2f asks for a person; this example rejects so it does not wait\n", score)
		_ = req.Respond(agent.ApprovalStatusRejected)
		return
	}
	fmt.Fprintf(os.Stderr, "[jev] approval score %.2f continues\n", score)
	_ = req.Respond(agent.ApprovalStatusApproved)
}

func requestText(req interfaces.LLMRequest) string {
	var b strings.Builder
	b.WriteString(req.SystemMessage)
	for _, msg := range req.Messages {
		b.WriteByte('\n')
		b.WriteString(msg.Content)
	}
	return b.String()
}
