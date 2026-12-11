package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	slacklib "github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
)

func newStopTestAdapter(t *testing.T) (*SlackAdapter, *[]slackCall, *[]*pb.PlatformFeedback) {
	t.Helper()
	a, calls, cleanup := newTestSlackAdapter(t)
	t.Cleanup(cleanup)
	var feedback []*pb.PlatformFeedback
	a.feedbackHandler = func(_ context.Context, fb *pb.PlatformFeedback) error {
		feedback = append(feedback, fb)
		return nil
	}
	return a, calls, &feedback
}

func callsTo(calls *[]slackCall, method string) []string {
	var bodies []string
	for _, c := range *calls {
		if c.Method == "/"+method {
			raw, _ := json.Marshal(c.Body)
			bodies = append(bodies, string(raw))
		}
	}
	return bodies
}

func sessionStatuses(calls *[]slackCall) []string {
	var out []string
	for _, c := range *calls {
		if c.Method == "/agents.sessions.setStatus" {
			out = append(out, fmt.Sprintf("%v %v %v", c.Body["status"], c.Body["channel_id"], c.Body["thread_ts"]))
		}
	}
	return out
}

func methodIndex(calls *[]slackCall, method string) int {
	return slices.IndexFunc(*calls, func(c slackCall) bool { return c.Method == "/"+method })
}

func chunk(conversationID string, kind pb.ContentChunk_ChunkType, text string) *pb.AgentResponse {
	return &pb.AgentResponse{
		ConversationId: conversationID,
		Payload:        &pb.AgentResponse_Content{Content: &pb.ContentChunk{Type: kind, Content: text}},
	}
}

func respond(t *testing.T, a *SlackAdapter, responses ...*pb.AgentResponse) {
	t.Helper()
	for _, r := range responses {
		if err := a.HandleAgentResponse(t.Context(), r); err != nil {
			t.Fatalf("HandleAgentResponse: %v", err)
		}
	}
}

func TestAgentSessionStopped_EventReachesAgentAsStop(t *testing.T) {
	a, calls, feedback := newStopTestAdapter(t)
	sessionCallsAtStop := -1
	a.feedbackHandler = func(_ context.Context, fb *pb.PlatformFeedback) error {
		sessionCallsAtStop = len(callsTo(calls, "agents.sessions.setStatus"))
		*feedback = append(*feedback, fb)
		return nil
	}
	payload := `{"type":"event_callback","team_id":"T1","event":{"type":"agent_session_stopped",` +
		`"channel":"C1","thread_ts":"1700000000.000001","user":"U1","event_ts":"1700000000.000005","streaming_message_ts":[]}}`
	parsed, err := slackevents.ParseEvent(json.RawMessage(payload), slackevents.OptionNoVerifyToken())
	if err != nil {
		t.Fatalf("ParseEvent: %v", err)
	}

	a.handleInnerEvent(t.Context(), parsed.InnerEvent, parsed.TeamID, json.RawMessage(payload))

	if len(*feedback) != 1 {
		t.Fatalf("a Stop press must forward one feedback event to the agent, got %d", len(*feedback))
	}
	fb := (*feedback)[0]
	if fb.GetConversationId() != "C1-1700000000.000001" {
		t.Errorf("STOP must name the session's thread conversation, got %q", fb.GetConversationId())
	}
	if fb.GetStreamControl().GetAction() != pb.StreamControl_STOP {
		t.Errorf("feedback must be a StreamControl STOP, got %v", fb.GetFeedback())
	}
	if fb.GetUser().GetId() != "U1" {
		t.Errorf("STOP must carry the Slack user who pressed Stop, got %q", fb.GetUser().GetId())
	}
	if sessionCallsAtStop != 0 {
		t.Errorf("STOP must reach the agent before the Slack session call, but %d session calls ran first", sessionCallsAtStop)
	}

	setStatus := callsTo(calls, "agents.sessions.setStatus")
	if len(setStatus) != 1 {
		t.Fatalf("the session must leave processing, or Slack keeps showing Stop; got %d setStatus calls", len(setStatus))
	}
	for _, want := range []string{`"status":"active"`, `"channel_id":"C1"`, `"thread_ts":"1700000000.000001"`} {
		if !strings.Contains(setStatus[0], want) {
			t.Errorf("setStatus must send %s, got %s", want, setStatus[0])
		}
	}
}

func TestAgentSessionStopped_DropsTheStoppedTurnUntilTheNextStart(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	const conv = "D1-1700000000.000001"

	respond(t, a, chunk(conv, pb.ContentChunk_START, ""), chunk(conv, pb.ContentChunk_DELTA, "partial "))
	a.handleAgentSessionStopped(t.Context(), &slackevents.AgentSessionStoppedEvent{
		Channel: "D1", ThreadTimestamp: "1700000000.000001", User: "U1",
	})
	if _, held := a.contentBuffers[conv]; held {
		t.Error("the stopped turn's partial reply must be released, since an aborted agent sends no END")
	}
	respond(t, a,
		&pb.AgentResponse{ConversationId: conv, Payload: &pb.AgentResponse_Status{Status: &pb.StatusUpdate{Status: pb.StatusUpdate_THINKING}}},
		chunk(conv, pb.ContentChunk_DELTA, "late"),
		chunk(conv, pb.ContentChunk_START, ""),
		chunk(conv, pb.ContentChunk_DELTA, "next answer"),
		chunk(conv, pb.ContentChunk_END, ""),
	)

	posts := callsTo(calls, "chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("only the turn after the stop may post, got %d posts", len(posts))
	}
	if !strings.Contains(posts[0], "next answer") {
		t.Errorf("the next turn's reply must post, got %s", posts[0])
	}
	for _, stale := range []string{"partial", "late"} {
		if strings.Contains(posts[0], stale) {
			t.Errorf("the stopped turn's text %q leaked into the next reply: %s", stale, posts[0])
		}
	}
	if n := len(callsTo(calls, "assistant.threads.setStatus")); n != 0 {
		t.Errorf("a stopped turn's status update must not reopen the loading state, got %d calls", n)
	}
}

func TestAgentSessionStopped_EndOrErrorClosesTheStoppedTurn(t *testing.T) {
	for _, closing := range []*pb.AgentResponse{
		chunk("D1-1.1", pb.ContentChunk_END, "ignored the stop"),
		{ConversationId: "D1-1.1", Payload: &pb.AgentResponse_Error{Error: &pb.ErrorResponse{Message: "ignored the stop"}}},
	} {
		a, calls, _ := newStopTestAdapter(t)
		a.handleAgentSessionStopped(t.Context(), &slackevents.AgentSessionStoppedEvent{Channel: "D1", ThreadTimestamp: "1.1"})

		respond(t, a, closing, chunk("D1-1.1", pb.ContentChunk_DELTA, "after"), chunk("D1-1.1", pb.ContentChunk_END, ""))

		posts := callsTo(calls, "chat.postMessage")
		if len(posts) != 1 || strings.Contains(posts[0], "ignored the stop") {
			t.Fatalf("%T must close the stopped turn without posting, so later output posts once; got %d posts", closing.Payload, len(posts))
		}
		if !strings.Contains(posts[0], "after") {
			t.Errorf("output after the stopped turn closed must post, got %s", posts[0])
		}
	}
}

func TestStoppedConversation(t *testing.T) {
	tests := []struct {
		name     string
		inFlight []string
		channel  string
		threadTS string
		want     string
	}{
		{"channel thread", nil, "C1", "1.1", "C1-1.1"},
		{"DM thread with its turn in flight", []string{"D1-1.1", "D1"}, "D1", "1.1", "D1-1.1"},
		{"top-level DM message with the DM turn in flight", []string{"D1"}, "D1", "1.1", "D1"},
		{"DM with no turn in flight", nil, "D1", "1.1", "D1-1.1"},
		{"channel thread ignores a DM-style key", []string{"C1"}, "C1", "1.1", "C1-1.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, _ := newTestAdapter()
			for _, id := range tt.inFlight {
				a.contentBuffers[id] = ""
			}
			if got := a.stoppedConversation(tt.channel, tt.threadTS); got != tt.want {
				t.Errorf("stoppedConversation(%q, %q) = %q, want %q", tt.channel, tt.threadTS, got, tt.want)
			}
		})
	}
}

func TestStopTurn_BoundsTrackedStops(t *testing.T) {
	a, _ := newTestAdapter()
	for i := range maxTrackedTurns + 10 {
		a.stopTurn(strings.Repeat("x", i+1))
	}
	if n := len(a.stoppedTurns); n != maxTrackedTurns {
		t.Errorf("stopped turns that never restart must stay bounded at %d, got %d", maxTrackedTurns, n)
	}
}

func TestAppMention_OpensAnAgentSessionSoSlackShowsStop(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	var dispatched int
	a.msgHandler = func(context.Context, *pb.Message) error {
		dispatched++
		return nil
	}

	a.handleAppMention(t.Context(), &slackevents.AppMentionEvent{Channel: "C1", User: "U1", Text: "<@B1> hi", TimeStamp: "1.1"}, "T1")

	if dispatched != 1 {
		t.Fatalf("the mention must reach the agent, got %d dispatches", dispatched)
	}
	if got := sessionStatuses(calls); !slices.Equal(got, []string{"processing C1 1.1"}) {
		t.Errorf("Slack shows Stop only for a processing session; got session updates %v", got)
	}
}

func TestAppMention_EndsTheAgentSessionWhenDispatchFails(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	a.msgHandler = func(context.Context, *pb.Message) error { return errors.New("agent unreachable") }

	a.handleAppMention(t.Context(), &slackevents.AppMentionEvent{Channel: "C1", User: "U1", Text: "<@B1> hi", TimeStamp: "1.1"}, "T1")

	if got := sessionStatuses(calls); !slices.Equal(got, []string{"processing C1 1.1", "active C1 1.1"}) {
		t.Errorf("a failed mention must not leave the session processing; got session updates %v", got)
	}
}

func TestHandleMessage_DMThreadReplyOpensAnAgentSessionSoSlackShowsStop(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	var dispatched int
	a.msgHandler = func(context.Context, *pb.Message) error {
		dispatched++
		return nil
	}

	a.handleMessage(t.Context(), &slackevents.MessageEvent{Channel: "D1", User: "U1", Text: "hi", TimeStamp: "2.2", ThreadTimeStamp: "1.1"}, "T1", nil)

	if dispatched != 1 {
		t.Fatalf("the DM thread reply must reach the agent, got %d dispatches", dispatched)
	}
	if got := sessionStatuses(calls); !slices.Equal(got, []string{"processing D1 1.1"}) {
		t.Errorf("Slack shows Stop only for a processing session; got session updates %v", got)
	}
}

func TestHandleMessage_DMThreadReplyEndsTheAgentSessionWhenDispatchFails(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	a.msgHandler = func(context.Context, *pb.Message) error { return errors.New("agent unreachable") }

	a.handleMessage(t.Context(), &slackevents.MessageEvent{Channel: "D1", User: "U1", Text: "hi", TimeStamp: "2.2", ThreadTimeStamp: "1.1"}, "T1", nil)

	if got := sessionStatuses(calls); !slices.Equal(got, []string{"processing D1 1.1", "active D1 1.1"}) {
		t.Errorf("a failed DM thread reply must not leave the session processing; got session updates %v", got)
	}
}

func TestHandleMessage_OpensNoAgentSessionOutsideADMThread(t *testing.T) {
	events := map[string]*slackevents.MessageEvent{
		"top-level DM":         {Channel: "D1", User: "U1", Text: "hi", TimeStamp: "1.1"},
		"channel thread reply": {Channel: "C1", User: "U1", Text: "hi", TimeStamp: "2.2", ThreadTimeStamp: "1.1"},
	}
	for name, ev := range events {
		for _, dispatchErr := range []error{nil, errors.New("agent unreachable")} {
			t.Run(fmt.Sprintf("%s, dispatch error: %v", name, dispatchErr), func(t *testing.T) {
				a, calls, _ := newStopTestAdapter(t)
				a.msgHandler = func(context.Context, *pb.Message) error { return dispatchErr }

				a.handleMessage(t.Context(), ev, "T1", nil)

				if got := sessionStatuses(calls); len(got) != 0 {
					t.Errorf("no agent session may be opened or ended here, got session updates %v", got)
				}
			})
		}
	}
}

func TestAgentReply_EndsTheAgentSessionAfterPosting(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	a.openSession(t.Context(), "C1", "1.1")

	respond(t, a, chunk("C1-1.1", pb.ContentChunk_START, ""), chunk("C1-1.1", pb.ContentChunk_DELTA, "answer"), chunk("C1-1.1", pb.ContentChunk_END, ""))

	if got := sessionStatuses(calls); !slices.Equal(got, []string{"processing C1 1.1", "active C1 1.1"}) {
		t.Fatalf("a finished reply must move the session out of processing; got session updates %v", got)
	}
	posted := methodIndex(calls, "chat.postMessage")
	ended := slices.IndexFunc(*calls, func(c slackCall) bool {
		return c.Method == "/agents.sessions.setStatus" && c.Body["status"] == "active"
	})
	if posted == -1 || posted > ended {
		t.Errorf("the session must end after the reply posts (post at %d, session update at %d)", posted, ended)
	}
}

func TestAgentReply_LeavesASessionItDidNotOpenAlone(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)

	respond(t, a, chunk("C1-1.1", pb.ContentChunk_START, ""), chunk("C1-1.1", pb.ContentChunk_DELTA, "answer"), chunk("C1-1.1", pb.ContentChunk_END, ""))

	if got := sessionStatuses(calls); len(got) != 0 {
		t.Errorf("a reply in a thread the adapter opened no session for must not call Slack's session API, got %v", got)
	}
}

func TestAgentReply_EmptyReplyOrErrorStillEndsTheAgentSession(t *testing.T) {
	for name, closing := range map[string]*pb.AgentResponse{
		"empty END": chunk("C1-1.1", pb.ContentChunk_END, ""),
		"error":     {ConversationId: "C1-1.1", Payload: &pb.AgentResponse_Error{Error: &pb.ErrorResponse{Message: "boom"}}},
	} {
		t.Run(name, func(t *testing.T) {
			a, calls, _ := newStopTestAdapter(t)
			a.openSession(t.Context(), "C1", "1.1")
			respond(t, a, chunk("C1-1.1", pb.ContentChunk_START, ""), closing)
			if got := sessionStatuses(calls); !slices.Equal(got, []string{"processing C1 1.1", "active C1 1.1"}) {
				t.Errorf("the session must leave processing, got session updates %v", got)
			}
		})
	}
}

func TestAgentSessionStopped_DropsAReplyAlreadyOnItsWayToSlack(t *testing.T) {
	a, _ := newTestAdapter()
	const conv = "C1-1.1"
	var posts int
	ok := func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/conversations.replies", func(w http.ResponseWriter, _ *http.Request) {
		a.stopTurn(conv)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{{"ts": "1.1"}}})
	})
	mux.HandleFunc("/chat.postMessage", func(w http.ResponseWriter, r *http.Request) {
		posts++
		ok(w, r)
	})
	mux.HandleFunc("/", ok)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a.client = slacklib.New("xoxb-fake", slacklib.OptionAPIURL(srv.URL+"/"))
	a.aiClient = &SlackAIClient{botToken: "xoxb-fake", httpClient: srv.Client(), baseURL: srv.URL}
	a.rateLimiter = NewRateLimiter(1000, 1000)

	respond(t, a, chunk(conv, pb.ContentChunk_START, ""), chunk(conv, pb.ContentChunk_DELTA, "answer"), chunk(conv, pb.ContentChunk_END, ""))

	if posts != 0 {
		t.Errorf("a stop during the thread lookup must keep the reply out of Slack, got %d posts", posts)
	}
}

func TestSetSlackStatus_DropsAStatusForATurnStoppedWhileItWaited(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	a.stopTurn("C1-1.1")

	if err := a.setSlackStatus(t.Context(), "C1-1.1", &pb.StatusUpdate{Status: pb.StatusUpdate_THINKING}); err != nil {
		t.Fatalf("setSlackStatus: %v", err)
	}

	if n := len(callsTo(calls, "assistant.threads.setStatus")); n != 0 {
		t.Errorf("a status that waited past the stop must not reopen the loading state, got %d calls", n)
	}
}

func TestAgentSessionStopped_NextMessageLetsStatusesThroughBeforeStart(t *testing.T) {
	a, calls, _ := newStopTestAdapter(t)
	a.msgHandler = func(context.Context, *pb.Message) error { return nil }
	const conv = "C1-1.1"
	a.handleAgentSessionStopped(t.Context(), &slackevents.AgentSessionStoppedEvent{Channel: "C1", ThreadTimestamp: "1.1", User: "U1"})

	a.handleAppMention(t.Context(), &slackevents.AppMentionEvent{
		Channel: "C1", User: "U1", Text: "<@B1> again", TimeStamp: "1.2", ThreadTimeStamp: "1.1",
	}, "T1")
	before := len(callsTo(calls, "assistant.threads.setStatus"))
	respond(t, a,
		&pb.AgentResponse{ConversationId: conv, Payload: &pb.AgentResponse_Status{Status: &pb.StatusUpdate{Status: pb.StatusUpdate_THINKING}}},
		chunk(conv, pb.ContentChunk_DELTA, "stale"),
		chunk(conv, pb.ContentChunk_END, ""),
	)

	if after := len(callsTo(calls, "assistant.threads.setStatus")); after != before+1 {
		t.Errorf("the next turn's status before its START must show, got %d new status calls", after-before)
	}
	if posts := callsTo(calls, "chat.postMessage"); len(posts) != 0 {
		t.Errorf("content stays dropped until the next turn's START, got posts %v", posts)
	}
}
