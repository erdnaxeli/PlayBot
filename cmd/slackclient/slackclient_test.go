package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/erdnaxeli/PlayBot/cmd/server/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	errTestRPC   = errors.New("rpc failed")
	errTestSlack = errors.New("slack failed")
)

type mockExecutor struct {
	mock.Mock
}

func (e *mockExecutor) Execute(ctx context.Context, message *rpc.TextMessage) (*rpc.Result, error) {
	args := e.Called(ctx, message)
	var result *rpc.Result
	if value := args.Get(0); value != nil {
		result = value.(*rpc.Result)
	}
	return result, args.Error(1)
}

type mockPoster struct {
	mock.Mock
}

func (p *mockPoster) PostMessage(ctx context.Context, channel, text string) error {
	return p.Called(ctx, channel, text).Error(0)
}

func newTestSlackHandler(secret string, executor playbotExecutor, poster slackMessagePoster, now time.Time) *slackEventsHandler {
	return &slackEventsHandler{
		signingSecret: secret,
		executor:      executor,
		poster:        poster,
		now:           func() time.Time { return now },
		queue:         make(chan slackEnvelope, 10),
		seen:          make(map[string]time.Time),
	}
}

func signedSlackRequest(t *testing.T, handler http.Handler, secret string, now time.Time, payload string) *httptest.ResponseRecorder {
	t.Helper()
	timestamp := fmt.Sprintf("%d", now.Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	_, err := fmt.Fprintf(mac, "v0:%s:%s", timestamp, payload)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodPost, slackEventsPath, strings.NewReader(payload))
	request.Header.Set("X-Slack-Request-Timestamp", timestamp)
	request.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func enqueueEvent(
	t *testing.T,
	handler *slackEventsHandler,
	secret string,
	now time.Time,
	eventJSON string,
) *httptest.ResponseRecorder {
	t.Helper()
	return signedSlackRequest(
		t,
		handler,
		secret,
		now,
		fmt.Sprintf(`{"type":"event_callback","event_id":"Ev1","event":%s}`, eventJSON),
	)
}

func messageEvent(message *rpc.TextMessage) slackEnvelope {
	return slackEnvelope{
		Event: slackEvent{
			Type:    "message",
			Channel: message.ChannelName,
			User:    message.PersonName,
			Text:    message.Msg,
		},
	}
}

func TestSlackEventsHandlerURLVerification(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	handler := newTestSlackHandler("secret", nil, nil, now)

	response := signedSlackRequest(t, handler, "secret", now,
		`{"type":"url_verification","challenge":"challenge-token"}`)

	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, `{"challenge":"challenge-token"}`, response.Body.String())
}

func TestSlackEventsHandlerForwardsMessageToRPC(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	executor := &mockExecutor{}
	poster := &mockPoster{}
	message := &rpc.TextMessage{ChannelName: "C123", PersonName: "U123", Msg: "!get"}
	executor.On("Execute", mock.Anything, message).Return(&rpc.Result{}, nil).Once()
	handler := newTestSlackHandler("secret", executor, poster, now)

	response := enqueueEvent(
		t,
		handler,
		"secret",
		now,
		`{"type":"message","user":"U123","channel":"C123","text":"!get"}`,
	)

	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, handler.handleEvent(context.Background(), <-handler.queue))
	executor.AssertExpectations(t)
	poster.AssertNotCalled(t, "PostMessage", mock.Anything, mock.Anything, mock.Anything)
}

func TestSlackEventsHandlerPostsRPCRepliesToSlack(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	executor := &mockExecutor{}
	poster := &mockPoster{}
	message := &rpc.TextMessage{ChannelName: "C123", PersonName: "U123", Msg: "!get"}
	executor.On("Execute", mock.Anything, message).Return(&rpc.Result{Msg: []*rpc.IrcMessage{
		{To: "C123", Msg: "\x0308[42] \x0303Artist\x0f"},
	}}, nil).Once()
	poster.On("PostMessage", mock.Anything, "C123", "[42] Artist").Return(nil).Once()
	handler := newTestSlackHandler("secret", executor, poster, now)

	response := enqueueEvent(
		t,
		handler,
		"secret",
		now,
		`{"type":"message","user":"U123","channel":"C123","text":"!get"}`,
	)

	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, handler.handleEvent(context.Background(), <-handler.queue))
	executor.AssertExpectations(t)
	poster.AssertExpectations(t)
}

func TestSlackEventsHandlerIgnoresNonUserMessages(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, event := range []string{
		`{"type":"message","user":"U123","channel":"C123","text":"hello","bot_id":"B123"}`,
		`{"type":"message","user":"U123","channel":"C123","text":"hello","subtype":"message_changed"}`,
		`{"type":"reaction_added","user":"U123","channel":"C123","text":"hello"}`,
		`{"type":"message","user":"U123","channel":"C123","text":"   "}`,
	} {
		t.Run(event, func(t *testing.T) {
			executor := &mockExecutor{}
			poster := &mockPoster{}
			handler := newTestSlackHandler("secret", executor, poster, now)

			response := signedSlackRequest(t, handler, "secret", now,
				fmt.Sprintf(`{"type":"event_callback","event":%s}`, event))

			require.Equal(t, http.StatusOK, response.Code)
			executor.AssertNotCalled(t, "Execute", mock.Anything, mock.Anything)
			poster.AssertNotCalled(t, "PostMessage", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestSlackEventsHandlerRejectsInvalidSignature(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	handler := newTestSlackHandler("secret", nil, nil, now)

	request := httptest.NewRequest(http.MethodPost, slackEventsPath, strings.NewReader(`{}`))
	request.Header.Set("X-Slack-Request-Timestamp", fmt.Sprintf("%d", now.Unix()))
	request.Header.Set("X-Slack-Signature", "v0=invalid")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusUnauthorized, response.Code)
}

func TestSlackEventsHandlerRejectsStaleSignature(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	handler := newTestSlackHandler("secret", nil, nil, now)
	response := signedSlackRequest(t, handler, "secret", now.Add(-slackSignatureAge-time.Second), `{}`)
	require.Equal(t, http.StatusUnauthorized, response.Code)
}

func TestSlackEventsHandlerRejectsInvalidMethod(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	handler := newTestSlackHandler("secret", nil, nil, now)

	request := httptest.NewRequest(http.MethodGet, slackEventsPath, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
}

func TestSlackEventsHandlerRejectsInvalidPayload(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	handler := newTestSlackHandler("secret", nil, nil, now)
	response := signedSlackRequest(t, handler, "secret", now, `{`)
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestSlackEventsHandlerReturnsRPCError(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	executor := &mockExecutor{}
	poster := &mockPoster{}
	message := &rpc.TextMessage{ChannelName: "C123", PersonName: "U123", Msg: "hello"}
	executor.On("Execute", mock.Anything, message).Return(nil, errTestRPC).Once()
	handler := newTestSlackHandler("secret", executor, poster, now)

	require.ErrorIs(t, handler.handleEvent(context.Background(), messageEvent(message)), errTestRPC)
	executor.AssertExpectations(t)
	poster.AssertNotCalled(t, "PostMessage", mock.Anything, mock.Anything, mock.Anything)
}

func TestSlackEventsHandlerReturnsSlackPostingError(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	executor := &mockExecutor{}
	poster := &mockPoster{}
	message := &rpc.TextMessage{ChannelName: "C123", PersonName: "U123", Msg: "hello"}
	executor.On("Execute", mock.Anything, message).
		Return(&rpc.Result{Msg: []*rpc.IrcMessage{{To: "C123", Msg: "reply"}}}, nil).Once()
	poster.On("PostMessage", mock.Anything, "C123", "reply").Return(errTestSlack).Once()
	handler := newTestSlackHandler("secret", executor, poster, now)

	require.ErrorIs(t, handler.handleEvent(context.Background(), messageEvent(message)), errTestSlack)
	executor.AssertExpectations(t)
	poster.AssertExpectations(t)
}

func TestSlackEventsHandlerDeduplicatesQueuedEvents(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	executor := &mockExecutor{}
	poster := &mockPoster{}
	handler := newTestSlackHandler("secret", executor, poster, now)
	payload := `{"type":"event_callback","event_id":"Ev1","event":{"type":"message","user":"U123","channel":"C123","text":"hello"}}`

	firstResponse := signedSlackRequest(t, handler, "secret", now, payload)
	secondResponse := signedSlackRequest(t, handler, "secret", now, payload)

	require.Equal(t, http.StatusOK, firstResponse.Code)
	require.Equal(t, http.StatusOK, secondResponse.Code)
	require.Len(t, handler.queue, 1)
	executor.AssertNotCalled(t, "Execute", mock.Anything, mock.Anything)
	poster.AssertNotCalled(t, "PostMessage", mock.Anything, mock.Anything, mock.Anything)
}

func TestSlackEventsHandlerRejectsFullQueue(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	executor := &mockExecutor{}
	poster := &mockPoster{}
	handler := newTestSlackHandler("secret", executor, poster, now)
	handler.queue = make(chan slackEnvelope, 1)
	handler.queue <- slackEnvelope{}

	payload := `{"type":"event_callback","event_id":"Ev1","event":{"type":"message","user":"U123","channel":"C123","text":"hello"}}`
	response := signedSlackRequest(t, handler, "secret", now, payload)

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Empty(t, handler.seen)
	executor.AssertNotCalled(t, "Execute", mock.Anything, mock.Anything)
	poster.AssertNotCalled(t, "PostMessage", mock.Anything, mock.Anything, mock.Anything)
}

func TestSlackAPIClientPostsMessages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		require.Equal(t, "application/json; charset=utf-8", r.Header.Get("Content-Type"))
		var request slackPostMessageRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, slackPostMessageRequest{Channel: "C123", Text: "hello"}, request)
		_, err := w.Write([]byte(`{"ok":true}`))
		require.NoError(t, err)
	}))
	defer server.Close()

	client := newSlackAPIClient("token")
	client.apiURL = server.URL
	require.NoError(t, client.PostMessage(context.Background(), "C123", "hello"))
}

func TestSlackAPIClientReportsAPIRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
		require.NoError(t, err)
	}))
	defer server.Close()

	client := newSlackAPIClient("token")
	client.apiURL = server.URL
	require.ErrorContains(t, client.PostMessage(context.Background(), "C123", "hello"), "channel_not_found")
}

func TestStripIRCFormatting(t *testing.T) {
	require.Equal(t, "[42] Artist", stripIRCFormatting("\x0308[42] \x0303Artist\x0f"))
}
