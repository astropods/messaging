package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astropods/messaging/internal/authz"
	"github.com/astropods/messaging/internal/store"
	"github.com/astropods/messaging/internal/store/chatstore"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
)

type queueChat struct {
	t         *testing.T
	h         *Handlers
	a         *WebAdapter
	st        *chatstore.Store
	conn      *SSEConnection
	mu        sync.Mutex
	forwarded []*pb.Message
	feedback  []*pb.PlatformFeedback
}

func newQueueChat(t *testing.T, cfg *pb.AgentConfig) *queueChat {
	t.Helper()
	h, st := newChatTitleHandlers(t)
	h.turns = newTurnTracker()
	h.agentConfigStore = store.NewAgentConfigStore()
	if cfg != nil {
		h.agentConfigStore.Set(cfg)
	}
	q := &queueChat{t: t, h: h, st: st}
	h.SetMessageHandler(func(_ context.Context, msg *pb.Message) error {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.forwarded = append(q.forwarded, msg)
		return nil
	})
	h.SetFeedbackHandler(func(_ context.Context, fb *pb.PlatformFeedback) error {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.feedback = append(q.feedback, fb)
		return nil
	})
	q.a = &WebAdapter{connManager: h.connManager, chatStore: st, turns: h.turns, handlers: h}
	q.conn = &SSEConnection{
		ID: "c", ConversationID: "conv-1", EventChan: make(chan SSEEvent, 256),
		Done: make(chan struct{}), CreatedAt: time.Now(),
	}
	h.connManager.Add(q.conn)
	return q
}

func (q *queueChat) send(content, mode string) *httptest.ResponseRecorder {
	q.t.Helper()
	body := `{"content":` + strconvQuote(content)
	if mode != "" {
		body += `,"mode":` + strconvQuote(mode)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/conv-1/messages", strings.NewReader(body+`}`))
	req.Header.Set("X-User-ID", "user-1")
	req.SetPathValue("id", "conv-1")
	w := httptest.NewRecorder()
	q.h.HandleSendMessage(w, req)
	return w
}

func (q *queueChat) reply(kind pb.ContentChunk_ChunkType, text string) {
	q.t.Helper()
	if err := q.a.HandleAgentResponse(q.t.Context(), &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload:        &pb.AgentResponse_Content{Content: &pb.ContentChunk{Type: kind, Content: text}},
	}); err != nil {
		q.t.Fatalf("agent response: %v", err)
	}
}

func (q *queueChat) contents() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.forwarded))
	for _, m := range q.forwarded {
		out = append(out, m.Content)
	}
	return out
}

func (q *queueChat) events() []SSEEvent {
	var out []SSEEvent
	for {
		select {
		case ev := <-q.conn.EventChan:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func (q *queueChat) queued() []chatstore.QueuedMessage {
	q.t.Helper()
	items, err := q.st.ListQueued(q.t.Context(), "conv-1")
	if err != nil {
		q.t.Fatalf("list queued: %v", err)
	}
	return items
}

func (q *queueChat) thread() []string {
	q.t.Helper()
	//nolint:dogsled // PageMessages returns (msgs, hasMore, oldestSeq, lastRole, err); only msgs and err matter here.
	msgs, _, _, _, err := q.st.PageMessages(q.t.Context(), "conv-1", 10, 0)
	if err != nil {
		q.t.Fatal(err)
	}
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Role+":"+m.Content)
	}
	return out
}

func eventNames(evs []SSEEvent) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Event)
	}
	return out
}

func mustStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status = %d, want %d, body %s", w.Code, want, w.Body.String())
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestASendDuringATurnWithoutAModeIsStillRefused(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("q2", ""), http.StatusConflict)
}

func TestAQueuedSendRunsAfterTheTurnEndsWithoutEndingTheStream(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	w := q.send("q2", sendModeQueue)
	mustStatus(t, w, http.StatusAccepted)
	var resp queuedSendResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Queued || resp.Delivery != "next_turn" {
		t.Fatalf("response = %s, want queued for the next turn", w.Body.String())
	}
	if got := q.contents(); !equalStrings(got, []string{"q1"}) {
		t.Fatalf("forwarded before END = %v, want only q1", got)
	}
	q.events()

	q.reply(pb.ContentChunk_END, "a1")

	if got := q.contents(); !equalStrings(got, []string{"q1", "q2"}) {
		t.Fatalf("forwarded after END = %v, want q1 then q2", got)
	}
	names := eventNames(q.events())
	for _, n := range names {
		if n == EventFinish {
			t.Fatalf("events after END = %v; a finish would end the queued turn on the client", names)
		}
	}
	if !strings.Contains(strings.Join(names, ","), EventInjected) {
		t.Fatalf("events after END = %v, want the queued user row injected", names)
	}
	if n := len(q.queued()); n != 0 {
		t.Fatalf("%d messages still waiting, want none", n)
	}

	q.reply(pb.ContentChunk_END, "a2")
	if names := eventNames(q.events()); !strings.Contains(strings.Join(names, ","), EventFinish) {
		t.Fatalf("events after the last END = %v, want a finish", names)
	}
}

func TestASteerRunsBeforeQueuedMessagesWhenTheAgentCannotTakeItMidTurn(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("later", sendModeQueue), http.StatusAccepted)
	mustStatus(t, q.send("sooner", sendModeSteer), http.StatusAccepted)

	q.reply(pb.ContentChunk_END, "a1")
	q.reply(pb.ContentChunk_END, "a2")

	if got := q.contents(); !equalStrings(got, []string{"q1", "sooner", "later"}) {
		t.Fatalf("forwarded = %v, want the steer before the queued message", got)
	}
}

func TestAStopPausesTheQueueUntilTheNextSend(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("waiting", sendModeQueue), http.StatusAccepted)

	cancel := httptest.NewRequest(http.MethodPost, "/api/conversations/conv-1/cancel", nil)
	cancel.Header.Set("X-User-ID", "user-1")
	cancel.SetPathValue("id", "conv-1")
	q.h.HandleCancel(httptest.NewRecorder(), cancel)

	paused, err := q.st.QueuePaused(t.Context(), "conv-1")
	if err != nil || !paused {
		t.Fatalf("paused = %v (err %v), want the stop to pause the queue", paused, err)
	}
	if got := q.contents(); !equalStrings(got, []string{"q1"}) {
		t.Fatalf("forwarded after stop = %v, want the waiting message held", got)
	}

	mustStatus(t, q.send("new", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	q.reply(pb.ContentChunk_END, "a-new")
	if got := q.contents(); !equalStrings(got, []string{"q1", "new", "waiting"}) {
		t.Fatalf("forwarded = %v, want the next send to resume the queue after it", got)
	}
}

func TestAnInterruptStopsTheTurnAndRunsTheMessageNow(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	q.reply(pb.ContentChunk_DELTA, "partial answer")

	w := q.send("change of plan", sendModeInterrupt)
	mustStatus(t, w, http.StatusAccepted)

	if got := q.contents(); !equalStrings(got, []string{"q1", "change of plan"}) {
		t.Fatalf("forwarded = %v, want the interrupt sent at once", got)
	}
	q.mu.Lock()
	stopped := len(q.feedback) == 1 && q.feedback[0].GetStreamControl().GetAction() == pb.StreamControl_STOP
	q.mu.Unlock()
	if !stopped {
		t.Fatalf("feedback = %v, want one StreamControl STOP", q.feedback)
	}
	roles := q.thread()
	want := []string{"user:q1", "assistant:partial answer", "user:change of plan"}
	if !equalStrings(roles, want) {
		t.Fatalf("thread = %v, want %v", roles, want)
	}
	if names := eventNames(q.events()); strings.Contains(strings.Join(names, ","), EventFinish) {
		t.Fatalf("events = %v; an interrupt must keep the stream open", names)
	}
}

func TestASteerReachesTheRunningTurnWhenTheAgentSupportsIt(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	q.reply(pb.ContentChunk_DELTA, "looking it up")

	w := q.send("use 2025 numbers", sendModeSteer)
	mustStatus(t, w, http.StatusAccepted)
	var resp queuedSendResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Delivery != "in_turn" {
		t.Fatalf("delivery = %q, want in_turn", resp.Delivery)
	}
	q.mu.Lock()
	steer := q.feedback[len(q.feedback)-1].GetSteer()
	q.mu.Unlock()
	if steer.GetContent() != "use 2025 numbers" || steer.GetMessageId() != resp.QueueItemID {
		t.Fatalf("steer feedback = %v, want the message and its queue id", steer)
	}

	if err := q.a.HandleAgentResponse(t.Context(), &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload:        &pb.AgentResponse_SteerOutcome{SteerOutcome: &pb.SteerOutcome{MessageId: resp.QueueItemID, Delivered: true}},
	}); err != nil {
		t.Fatal(err)
	}
	q.reply(pb.ContentChunk_DELTA, "with 2025 numbers")
	q.reply(pb.ContentChunk_END, "")

	if got := q.contents(); !equalStrings(got, []string{"q1"}) {
		t.Fatalf("forwarded = %v; a delivered steer must not run as another turn", got)
	}
	if n := len(q.queued()); n != 0 {
		t.Fatalf("%d messages still waiting, want none", n)
	}
	roles := q.thread()
	want := []string{"user:q1", "assistant:looking it up", "user:use 2025 numbers", "assistant:with 2025 numbers"}
	if !equalStrings(roles, want) {
		t.Fatalf("thread = %v, want %v", roles, want)
	}
}

func TestAnUndeliveredSteerRunsAsTheNextTurn(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	w := q.send("too late", sendModeSteer)
	mustStatus(t, w, http.StatusAccepted)
	var resp queuedSendResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)

	if err := q.a.HandleAgentResponse(t.Context(), &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload:        &pb.AgentResponse_SteerOutcome{SteerOutcome: &pb.SteerOutcome{MessageId: resp.QueueItemID, Reason: "finished"}},
	}); err != nil {
		t.Fatal(err)
	}
	q.reply(pb.ContentChunk_END, "a1")

	if got := q.contents(); !equalStrings(got, []string{"q1", "too late"}) {
		t.Fatalf("forwarded = %v, want the undelivered steer as the next turn", got)
	}
}

func TestAnAgentErrorPausesTheQueue(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("waiting", sendModeQueue), http.StatusAccepted)

	if err := q.a.HandleAgentResponse(t.Context(), &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload:        &pb.AgentResponse_Error{Error: &pb.ErrorResponse{Message: "boom"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := q.contents(); !equalStrings(got, []string{"q1"}) {
		t.Fatalf("forwarded = %v, want the waiting message held after an error", got)
	}
	if paused, _ := q.st.QueuePaused(t.Context(), "conv-1"); !paused {
		t.Fatal("want the error to pause the queue")
	}
}

func TestAWaitingMessageCanBeRemovedButNotOnceTheAgentHasIt(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("queued", sendModeQueue), http.StatusAccepted)
	mustStatus(t, q.send("steered", sendModeSteer), http.StatusAccepted)

	byContent := map[string]string{}
	for _, m := range q.queued() {
		byContent[m.Content] = m.ID
	}
	del := func(id string) int {
		req := httptest.NewRequest(http.MethodDelete, "/api/conversations/conv-1/queue/"+id, nil)
		req.Header.Set("X-User-ID", "user-1")
		req.SetPathValue("id", "conv-1")
		req.SetPathValue("itemId", id)
		w := httptest.NewRecorder()
		q.h.HandleDeleteQueued(w, req)
		return w.Code
	}
	if got := del(byContent["steered"]); got != http.StatusConflict {
		t.Fatalf("delete forwarded steer = %d, want 409", got)
	}
	if got := del(byContent["queued"]); got != http.StatusNoContent {
		t.Fatalf("delete queued = %d, want 204", got)
	}
	if got := del(byContent["queued"]); got != http.StatusNotFound {
		t.Fatalf("delete again = %d, want 404", got)
	}
}

func TestTheQueueRefusesMessagesPastItsLimit(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	for i := 0; i < chatstore.MaxQueuedPerConversation; i++ {
		mustStatus(t, q.send("m", sendModeQueue), http.StatusAccepted)
	}
	w := q.send("one too many", sendModeQueue)
	mustStatus(t, w, http.StatusConflict)
	if !strings.Contains(w.Body.String(), "queue_full") {
		t.Fatalf("body = %s, want queue_full", w.Body.String())
	}
}

func TestTheConversationReadCarriesTheQueue(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("waiting", sendModeQueue), http.StatusAccepted)

	req := httptest.NewRequest(http.MethodGet, "/api/chat/conversations/conv-1", nil)
	req.Header.Set("X-User-ID", "user-1")
	req.SetPathValue("id", "conv-1")
	w := httptest.NewRecorder()
	q.h.HandleGetChatConversation(w, req)
	mustStatus(t, w, http.StatusOK)
	var got getChatConversationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.QueuedMessages) != 1 || got.QueuedMessages[0].Content != "waiting" || got.QueuedMessages[0].Lane != "queue" {
		t.Fatalf("queued_messages = %+v, want the waiting message", got.QueuedMessages)
	}
}

func TestAMessageQueuedAsTheTurnEndsIsNeverStranded(t *testing.T) {
	for i := 0; i < 50; i++ {
		q := newQueueChat(t, nil)
		mustStatus(t, q.send("q1", ""), http.StatusOK)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			q.send("racer", sendModeQueue)
		}()
		go func() {
			defer wg.Done()
			q.reply(pb.ContentChunk_END, "a1")
		}()
		wg.Wait()
		got := q.contents()
		ran := len(got) == 2 && got[1] == "racer"
		waiting := len(q.queued()) == 1 && q.h.turns.isStreaming("conv-1")
		if !ran && !waiting {
			t.Fatalf("iteration %d: forwarded %v, waiting %d, streaming %v: the message has no turn to run it",
				i, got, len(q.queued()), q.h.turns.isStreaming("conv-1"))
		}
	}
}

func (q *queueChat) queuedID(content string) string {
	q.t.Helper()
	for _, m := range q.queued() {
		if m.Content == content {
			return m.ID
		}
	}
	q.t.Fatalf("no waiting message %q", content)
	return ""
}

func (q *queueChat) route(handler func(http.ResponseWriter, *http.Request), method, id, suffix, body string) *httptest.ResponseRecorder {
	q.t.Helper()
	req := httptest.NewRequest(method, "/api/conversations/conv-1/queue/"+id+suffix, strings.NewReader(body))
	req.Header.Set("X-User-ID", "user-1")
	req.SetPathValue("id", "conv-1")
	req.SetPathValue("itemId", id)
	w := httptest.NewRecorder()
	handler(w, req)
	return w
}

func TestReplacingAWaitingMessageChangesWhatRunsButNotAHeldSteer(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	mustStatus(t, q.send("draft", sendModeQueue), http.StatusAccepted)
	mustStatus(t, q.send("steered", sendModeSteer), http.StatusAccepted)

	mustStatus(t, q.route(q.h.HandleUpdateQueued, http.MethodPut, q.queuedID("draft"), "", `{"content":"final"}`), http.StatusNoContent)
	mustStatus(t, q.route(q.h.HandleUpdateQueued, http.MethodPut, q.queuedID("steered"), "", `{"content":"x"}`), http.StatusConflict)

	q.reply(pb.ContentChunk_END, "")
	q.reply(pb.ContentChunk_START, "")
	q.reply(pb.ContentChunk_END, "")
	if got := q.contents(); !equalStrings(got, []string{"q1", "steered", "final"}) {
		t.Fatalf("forwarded = %v, want the replaced text to run, after the steer the ended turn never delivered", got)
	}
}

func TestRunningAWaitingMessageNowFromAPausedQueueStartsItsTurn(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	mustStatus(t, q.send("later", sendModeQueue), http.StatusAccepted)
	cancel := httptest.NewRequest(http.MethodPost, "/api/conversations/conv-1/cancel", nil)
	cancel.Header.Set("X-User-ID", "user-1")
	cancel.SetPathValue("id", "conv-1")
	q.h.HandleCancel(httptest.NewRecorder(), cancel)

	mustStatus(t, q.route(q.h.HandleInterruptQueued, http.MethodPost, q.queuedID("later"), "/interrupt", ""), http.StatusAccepted)

	if got := q.contents(); !equalStrings(got, []string{"q1", "later"}) {
		t.Fatalf("forwarded = %v, want the message run at once", got)
	}
	if paused, err := q.st.QueuePaused(t.Context(), "conv-1"); err != nil || paused {
		t.Fatalf("paused = %v (err %v), want running a message by hand to resume the queue", paused, err)
	}
}

func TestAnInterruptReturnsHeldSteersToWaitingAndIgnoresTheirLateOutcome(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	q.reply(pb.ContentChunk_DELTA, "partial")
	w := q.send("held", sendModeSteer)
	mustStatus(t, w, http.StatusAccepted)
	var held queuedSendResponse
	_ = json.Unmarshal(w.Body.Bytes(), &held)

	mustStatus(t, q.send("now", sendModeInterrupt), http.StatusAccepted)
	q.reply(pb.ContentChunk_START, "")

	items := q.queued()
	if len(items) != 1 || items[0].ID != held.QueueItemID || items[0].Forwarded {
		t.Fatalf("queue = %+v, want the held steer back to waiting once its turn was halted", items)
	}
	if err := q.a.HandleAgentResponse(t.Context(), &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload:        &pb.AgentResponse_SteerOutcome{SteerOutcome: &pb.SteerOutcome{MessageId: held.QueueItemID, Delivered: true}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := q.thread(); !equalStrings(got, []string{"user:q1", "assistant:partial", "user:now"}) {
		t.Fatalf("thread = %v, want the old turn's late outcome kept out of the interrupt turn", got)
	}
	if n := len(q.queued()); n != 1 {
		t.Fatalf("%d waiting, want the steer still waiting to run next", n)
	}
}

func TestAFailedDispatchPutsTheMessageBackAndPausesTheQueue(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	if _, err := q.st.Enqueue(t.Context(), chatstore.QueuedMessage{
		ConversationID: "conv-1", UserID: "user-1", Lane: chatstore.LaneQueue,
		Content: "with a file", AttachmentsJSON: `[{"key":"deleted-since"}]`,
	}); err != nil {
		t.Fatal(err)
	}

	q.reply(pb.ContentChunk_END, "")

	if got := q.contents(); !equalStrings(got, []string{"q1"}) {
		t.Fatalf("forwarded = %v, want the failing message held back", got)
	}
	if items := q.queued(); len(items) != 1 || items[0].Content != "with a file" {
		t.Fatalf("queue = %+v, want the message restored instead of lost", items)
	}
	if paused, err := q.st.QueuePaused(t.Context(), "conv-1"); err != nil || !paused {
		t.Fatalf("paused = %v (err %v), want the failure to pause the queue", paused, err)
	}
	names := strings.Join(eventNames(q.events()), ",")
	if !strings.Contains(names, EventFinish) {
		t.Fatalf("events = %v, want the turn finished when nothing started after it", names)
	}
}

func TestABareClaimAtTheEndOfATurnDoesNotHoldBackItsFinish(t *testing.T) {
	q := newQueueChat(t, nil)
	if !q.h.turns.claim("conv-1") {
		t.Fatal("claim")
	}
	if q.a.startNextQueued(t.Context(), "conv-1") {
		t.Fatal("a claim that never starts a turn withheld the finish, so the client would stay streaming")
	}
	q.h.turns.release("conv-1")

	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	if !q.a.startNextQueued(t.Context(), "conv-1") {
		t.Fatal("a started turn did not withhold the finish")
	}
}

// fakeAuthz answers each Authorize call in turn; the last answer repeats.
type fakeAuthz struct {
	mu      sync.Mutex
	answers []authz.Result
	errs    []error
}

func (f *fakeAuthz) Authorize(context.Context, string, string, string, string) (authz.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	res, err := f.answers[0], f.errs[0]
	if len(f.answers) > 1 {
		f.answers, f.errs = f.answers[1:], f.errs[1:]
	}
	return res, err
}

func TestASynchronousTransportCanRunAQueuedMessageWithoutDeadlock(t *testing.T) {
	q := newQueueChat(t, nil)
	// A synchronous transport delivers the whole reply, END included, before msgHandler returns.
	q.h.SetMessageHandler(func(_ context.Context, msg *pb.Message) error {
		q.mu.Lock()
		q.forwarded = append(q.forwarded, msg)
		q.mu.Unlock()
		if msg.Content == "queued" {
			q.reply(pb.ContentChunk_START, "")
			q.reply(pb.ContentChunk_END, "done")
		}
		return nil
	})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	mustStatus(t, q.send("queued", sendModeQueue), http.StatusAccepted)

	ended := make(chan struct{})
	go func() {
		q.reply(pb.ContentChunk_END, "")
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("END of a turn whose queued follow-up replies synchronously never returned")
	}
	if got := q.contents(); !equalStrings(got, []string{"q1", "queued"}) {
		t.Fatalf("forwarded = %v", got)
	}
	if !strings.Contains(strings.Join(eventNames(q.events()), ","), EventFinish) {
		t.Fatal("the synchronous follow-up ended without a finish")
	}
}

func TestASteerStillHeldAtTheEndOfATurnRunsNext(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	mustStatus(t, q.send("late steer", sendModeSteer), http.StatusAccepted)

	q.reply(pb.ContentChunk_END, "answer")

	if got := q.contents(); !equalStrings(got, []string{"q1", "late steer"}) {
		t.Fatalf("forwarded = %v, want a steer the agent never delivered to run as the next turn", got)
	}
}

func TestAnAuthzErrorAtDispatchKeepsTheMessageAndPausesTheQueue(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	mustStatus(t, q.send("waiting", sendModeQueue), http.StatusAccepted)
	q.h.SetAuthorizer(&fakeAuthz{answers: []authz.Result{{}}, errs: []error{errors.New("authz unreachable")}})

	q.reply(pb.ContentChunk_END, "")

	if items := q.queued(); len(items) != 1 || items[0].Content != "waiting" {
		t.Fatalf("queue = %+v, want the message kept through a failed access check", items)
	}
	if paused, err := q.st.QueuePaused(t.Context(), "conv-1"); err != nil || !paused {
		t.Fatalf("paused = %v (err %v), want the queue paused", paused, err)
	}

	q.h.SetAuthorizer(&fakeAuthz{answers: []authz.Result{{Allowed: true}, {Allowed: false}}, errs: []error{nil, nil}})
	mustStatus(t, q.route(q.h.HandleInterruptQueued, http.MethodPost, q.queuedID("waiting"), "/interrupt", ""), http.StatusAccepted)
	if n := len(q.queued()); n != 0 {
		t.Fatalf("%d waiting, want a message from a user without access dropped", n)
	}
}

func TestARefusedSteerWhoseTurnAlreadyEndedStillRuns(t *testing.T) {
	q := newQueueChat(t, &pb.AgentConfig{SupportsSteering: true})
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	w := q.send("steer", sendModeSteer)
	mustStatus(t, w, http.StatusAccepted)
	var resp queuedSendResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	// The turn ends on a path that left the steer held, as when END raced the forward.
	q.h.turns.clear("conv-1")

	if err := q.a.HandleAgentResponse(t.Context(), &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload:        &pb.AgentResponse_SteerOutcome{SteerOutcome: &pb.SteerOutcome{MessageId: resp.QueueItemID, Reason: "no-run"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := q.contents(); !equalStrings(got, []string{"q1", "steer"}) {
		t.Fatalf("forwarded = %v, want the refused steer to start a turn when none is running", got)
	}
}

func TestAFailedSendStillLetsAWaitingMessageRun(t *testing.T) {
	q := newQueueChat(t, nil)
	mustStatus(t, q.send("q1", ""), http.StatusOK)
	q.reply(pb.ContentChunk_START, "")
	q.reply(pb.ContentChunk_END, "")
	// A queued send whose recheck met this send's claim left its message waiting.
	if _, err := q.st.Enqueue(t.Context(), chatstore.QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Content: "waiting"}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/conv-1/messages",
		strings.NewReader(`{"content":"x","attachments":[{"key":"missing"}]}`))
	req.Header.Set("X-User-ID", "user-1")
	req.SetPathValue("id", "conv-1")
	w := httptest.NewRecorder()
	q.h.HandleSendMessage(w, req)
	mustStatus(t, w, http.StatusBadRequest)

	if got := q.contents(); !equalStrings(got, []string{"q1", "waiting"}) {
		t.Fatalf("forwarded = %v, want the waiting message run once the failed send let go of the turn", got)
	}
}
