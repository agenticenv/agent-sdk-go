package restate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/agenticenv/agent-sdk-go/internal/types"
)

func TestSendApprovalReply_AbandonsBackgroundSendOnDone(t *testing.T) {
	replyCh := make(chan approvalReply) // unbuffered and never read: forces the background path
	done := make(chan struct{})

	sendApprovalReply(context.Background(), done, replyCh, approvalReply{approvalToken: "t", status: types.ApprovalStatusApproved})
	close(done)

	// After done, nothing should be delivered even if a reader shows up later.
	time.Sleep(20 * time.Millisecond)
	select {
	case <-replyCh:
		t.Fatal("reply delivered after run completed")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSendApprovalReply_DeliversWhenBuffered(t *testing.T) {
	replyCh := make(chan approvalReply, 1)
	sendApprovalReply(context.Background(), make(chan struct{}), replyCh, approvalReply{approvalToken: "t", status: types.ApprovalStatusRejected})
	got := <-replyCh
	require.Equal(t, "t", got.approvalToken)
	require.Equal(t, types.ApprovalStatusRejected, got.status)
}
