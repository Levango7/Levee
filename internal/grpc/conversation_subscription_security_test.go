package grpc

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/nexus/levee/internal/grpc/pb"
)

func TestSubscribeConversation_RejectsAnotherUsersSession(t *testing.T) {
	engine := newTestConversationEngine()
	svc := NewConversationService(engine, nil)
	sess, err := engine.NewSession("alice")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(ContextWithSubject(context.Background(), "bob"))
	cancel()
	err = svc.SubscribeConversation(&pb.SubscribeRequest{Source: sess.ID}, &fakeConvStream{ctx: ctx})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, 0, subscriberCount(svc))
}

func TestSubscribeConversation_RejectsUnknownSession(t *testing.T) {
	svc := NewConversationService(newTestConversationEngine(), nil)
	ctx, cancel := context.WithCancel(ContextWithSubject(context.Background(), "alice"))
	cancel()
	err := svc.SubscribeConversation(&pb.SubscribeRequest{Source: "missing"}, &fakeConvStream{ctx: ctx})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Equal(t, 0, subscriberCount(svc))
}

func TestSubscribeConversation_RequiresVerifiedIdentity(t *testing.T) {
	svc := NewConversationService(newTestConversationEngine(), nil)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), actorKey{}, "asserted-only"))
	cancel()
	for _, source := range []string{"", "some-session"} {
		err := svc.SubscribeConversation(&pb.SubscribeRequest{Source: source}, &fakeConvStream{ctx: ctx})
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	}
	assert.Equal(t, 0, subscriberCount(svc))
}

func TestSubscribeConversation_EmptyFilterStreamsOnlyOwnSessions(t *testing.T) {
	engine := newTestConversationEngine()
	svc := NewConversationService(engine, nil)
	aliceSession, err := engine.NewSession("alice")
	require.NoError(t, err)
	bobSession, err := engine.NewSession("bob")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(ContextWithSubject(context.Background(), "bob"))
	stream := &fakeConvStream{ctx: ctx}
	done := make(chan error, 1)
	go func() {
		done <- svc.SubscribeConversation(&pb.SubscribeRequest{}, stream)
	}()
	require.Eventually(t, func() bool { return subscriberCount(svc) == 1 }, time.Second, time.Millisecond)

	svc.broadcastReply(&pb.ReplyMessage{SessionId: aliceSession.ID, Text: "alice private"})
	svc.broadcastReply(&pb.ReplyMessage{SessionId: bobSession.ID, Text: "bob reply"})
	cancel()
	require.NoError(t, <-done)
	require.Len(t, stream.replies, 1)
	assert.Equal(t, bobSession.ID, stream.replies[0].GetSessionId())
	assert.Equal(t, "bob reply", stream.replies[0].GetText())
}

func TestSubscribeConversation_SpecificSessionReceivesOwnReply(t *testing.T) {
	engine := newTestConversationEngine()
	svc := NewConversationService(engine, nil)
	sess, err := engine.NewSession("alice")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(ContextWithSubject(context.Background(), "alice"))
	stream := &fakeConvStream{ctx: ctx}
	done := make(chan error, 1)
	go func() {
		done <- svc.SubscribeConversation(&pb.SubscribeRequest{Source: sess.ID}, stream)
	}()
	require.Eventually(t, func() bool { return subscriberCount(svc) == 1 }, time.Second, time.Millisecond)
	svc.broadcastReply(&pb.ReplyMessage{SessionId: sess.ID, Text: "own reply"})
	cancel()
	require.NoError(t, <-done)
	require.Len(t, stream.replies, 1)
	assert.Equal(t, "own reply", stream.replies[0].GetText())
}

func TestConversationPrincipal_AssertedActorDoesNotOverrideVerifiedSubject(t *testing.T) {
	ctx := context.WithValue(ContextWithSubject(context.Background(), "alice"), actorKey{}, "mallory")
	req := httptest.NewRequest("POST", "/conversation/sessions", nil).WithContext(ctx)
	assert.Equal(t, "alice", conversationPrincipal(req, "mallory"))
}

func TestSendMessage_AssertedActorDoesNotOverrideVerifiedSubject(t *testing.T) {
	engine := newTestConversationEngine()
	svc := NewConversationService(engine, nil)
	ctx := context.WithValue(ContextWithSubject(context.Background(), "alice"), actorKey{}, "mallory")

	reply, err := svc.SendMessage(ctx, &pb.SendMessageRequest{UserId: "mallory", Text: "/help"})
	require.NoError(t, err)
	sess, err := engine.GetSession(reply.GetSessionId())
	require.NoError(t, err)
	assert.Equal(t, "alice", sess.UserID)
}
