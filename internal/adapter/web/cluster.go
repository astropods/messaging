package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/astropods/messaging/internal/cluster"
	"github.com/astropods/messaging/internal/store"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
)

// ownerHeartbeat keeps owner rows well inside chatstore.TurnOwnerTTL.
const ownerHeartbeat = 10 * time.Second

// replayWait bounds how long a subscribe on a non-owner waits for the owner's buffered events.
const replayWait = 2 * time.Second

// orphanReapInterval closes turns whose sidecar died, which no startup reap covers on a shared store.
const orphanReapInterval = time.Minute

// stopAckWait bounds how long a forwarded stop waits before stopping here instead.
const stopAckWait = 2 * time.Second

// answerAckWait bounds how long a forwarded answer waits for the owner's result.
const answerAckWait = 2 * time.Second

// Bus is the part of cluster.Bus the web adapter uses.
type Bus interface {
	Pod() string
	Publish(kind, conversationID string, data any)
	Handle(kind string, fn func(cluster.Envelope))
}

type stopMessage struct {
	To   string   `json:"to"`
	ID   string   `json:"id"`
	User *pb.User `json:"user"`
}

type stoppedMessage struct {
	To string `json:"to"`
	ID string `json:"id"`
}

// answeredMessage is the owner's result for a forwarded answer. Failure is set when the owner recorded nothing.
type answeredMessage struct {
	To      string              `json:"to"`
	ID      string              `json:"id"`
	Status  string              `json:"status,omitempty"`
	Action  pb.RenderableAction `json:"action,omitempty"`
	Failure answerFailure       `json:"failure,omitempty"`
}

type answerFailure string

const (
	answerNotFound answerFailure = "not_found"
	answerFailed   answerFailure = "failed"
)

type answerMessage struct {
	To            string                 `json:"to"`
	ID            string                 `json:"id"`
	UserID        string                 `json:"user_id"`
	InteractionID string                 `json:"interaction_id"`
	Action        pb.RenderableAction    `json:"action"`
	Text          string                 `json:"text"`
	Response      *pb.RenderableResponse `json:"-"`
	ResponseJSON  json.RawMessage        `json:"response"`
}

func (m answerMessage) MarshalJSON() ([]byte, error) {
	type wire answerMessage
	w := wire(m)
	if m.Response != nil {
		raw, err := protojson.Marshal(m.Response)
		if err != nil {
			return nil, err
		}
		w.ResponseJSON = raw
	}
	return json.Marshal(w)
}

// watchMessage with Replay asks the owner named by To for the live turn's buffered events.
// Without Replay it renews an existing watch with whichever sidecar runs the turn.
type watchMessage struct {
	To     string `json:"to,omitempty"`
	Replay bool   `json:"replay,omitempty"`
}

type turnStartedMessage struct{}

// clusterState is what a non-owner tracks about conversations it watches on another sidecar.
type clusterState struct {
	mu       sync.Mutex
	watching map[string]watch
	replayed map[string][]chan struct{}
	acks     map[string]chan struct{}
	answers  map[string]chan answeredMessage
	owned    map[string]bool
}

func newClusterState() *clusterState {
	return &clusterState{
		watching: map[string]watch{},
		replayed: map[string][]chan struct{}{},
		acks:     map[string]chan struct{}{},
		answers:  map[string]chan answeredMessage{},
		owned:    map[string]bool{},
	}
}

func (c *clusterState) awaitAnswered(id string) <-chan answeredMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan answeredMessage, 1)
	c.answers[id] = ch
	return ch
}

func (c *clusterState) signalAnswered(m answeredMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.answers[m.ID]; ok {
		ch <- m
		delete(c.answers, m.ID)
	}
}

func (c *clusterState) dropAnswered(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.answers, id)
}

func (c *clusterState) awaitAck(id string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan struct{})
	c.acks[id] = ch
	return ch
}

func (c *clusterState) signalAck(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.acks[id]; ok {
		close(ch)
		delete(c.acks, id)
	}
}

func (c *clusterState) dropAck(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.acks, id)
}

// startedTurns records the owned set and returns the conversations that were not owned before.
func (c *clusterState) startedTurns(owned []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := make(map[string]bool, len(owned))
	var started []string
	for _, id := range owned {
		next[id] = true
		if !c.owned[id] {
			started = append(started, id)
		}
	}
	c.owned = next
	return started
}

type watch struct {
	owner   string
	expires time.Time
}

func (c *clusterState) markWatching(conversationID, owner string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.watching[conversationID] = watch{owner: owner, expires: time.Now().Add(watchTTL)}
}

func (c *clusterState) stopWatching(conversationID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.watching, conversationID)
}

func (c *clusterState) isWatching(conversationID string) bool {
	return c.watchedOwner(conversationID) != ""
}

// watchedOwner names the sidecar this one watches the conversation on, or "" when it watches none.
func (c *clusterState) watchedOwner(conversationID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.watching[conversationID]
	if ok && time.Now().After(w.expires) {
		delete(c.watching, conversationID)
		return ""
	}
	return w.owner
}

func (c *clusterState) awaitReplay(conversationID string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan struct{})
	c.replayed[conversationID] = append(c.replayed[conversationID], ch)
	return ch
}

func (c *clusterState) signalReplay(conversationID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.replayed[conversationID] {
		close(ch)
	}
	delete(c.replayed, conversationID)
}

// SetCluster connects this adapter to the other sidecars on the shared chat store.
// Call after Initialize and SetChatStore, before Start.
func (a *WebAdapter) SetCluster(bus Bus) {
	if bus == nil || a.handlers == nil || a.chatStore == nil || !a.chatStore.Shared() {
		return
	}
	a.cluster = bus
	a.handlers.cluster = bus
	a.handlers.clusterState = newClusterState()
	a.turnsChanged = a.turns.watchChanges()
	a.connManager.SetRelay(bus.Publish)

	h := a.handlers
	bus.Handle(busSSE, func(env cluster.Envelope) {
		if h.clusterState.watchedOwner(env.Conversation) != env.From {
			return
		}
		var m sseMessage
		if err := json.Unmarshal(env.Data, &m); err != nil {
			slog.Warn("web cluster: bad sse message dropped", "error", err)
			return
		}
		a.connManager.Mirror(env.Conversation, m.Events, false)
	})
	bus.Handle(busClose, func(env cluster.Envelope) {
		if h.clusterState.watchedOwner(env.Conversation) == env.From {
			h.clusterState.stopWatching(env.Conversation)
			a.connManager.CloseMirrored(env.Conversation)
		}
	})
	bus.Handle(busWatch, func(env cluster.Envelope) {
		var m watchMessage
		if err := json.Unmarshal(env.Data, &m); err != nil {
			return
		}
		switch {
		case m.Replay && m.To == bus.Pod():
			a.connManager.Watch(env.Conversation, env.From, true)
		case !m.Replay && a.turns.isStreaming(env.Conversation):
			a.connManager.Watch(env.Conversation, env.From, false)
		}
	})
	bus.Handle(busTurnStarted, func(env cluster.Envelope) {
		if a.connManager.GetConnectionCount(env.Conversation) > 0 {
			h.clusterState.stopWatching(env.Conversation)
			go h.watchRemote(context.Background(), env.Conversation, env.From)
		}
	})
	bus.Handle(busStopped, func(env cluster.Envelope) {
		var m stoppedMessage
		if err := json.Unmarshal(env.Data, &m); err == nil && m.To == bus.Pod() {
			h.clusterState.signalAck(m.ID)
		}
	})
	bus.Handle(busReplay, func(env cluster.Envelope) {
		var m replayMessage
		if err := json.Unmarshal(env.Data, &m); err != nil {
			slog.Warn("web cluster: bad replay message dropped", "error", err)
			return
		}
		if m.To != bus.Pod() {
			return
		}
		a.connManager.Mirror(env.Conversation, m.Events, true)
		h.clusterState.signalReplay(env.Conversation)
	})
	bus.Handle(busStop, func(env cluster.Envelope) {
		var m stopMessage
		if err := json.Unmarshal(env.Data, &m); err != nil || m.To != bus.Pod() {
			return
		}
		go func() {
			h.stopTurn(context.Background(), env.Conversation, m.User)
			bus.Publish(busStopped, env.Conversation, stoppedMessage{To: env.From, ID: m.ID})
		}()
	})
	bus.Handle(busAnswer, func(env cluster.Envelope) {
		var m answerMessage
		if err := json.Unmarshal(env.Data, &m); err != nil || m.To != bus.Pod() {
			return
		}
		resp := &pb.RenderableResponse{}
		if err := protojson.Unmarshal(m.ResponseJSON, resp); err != nil {
			slog.Warn("web cluster: bad interaction answer dropped", "conversation_id", env.Conversation, "error", err)
			return
		}
		go h.forwardedAnswer(env.Conversation, env.From, m, resp)
	})
	bus.Handle(busAnswered, func(env cluster.Envelope) {
		var m answeredMessage
		if err := json.Unmarshal(env.Data, &m); err == nil && m.To == bus.Pod() {
			h.clusterState.signalAnswered(m)
		}
	})
}

// forwardedAnswer records and applies an answer another sidecar received. The record
// admits one answer per interaction, so a repeated forward is never delivered twice.
func (h *Handlers) forwardedAnswer(conversationID, from string, m answerMessage, resp *pb.RenderableResponse) {
	ctx := context.Background()
	reply := answeredMessage{To: from, ID: m.ID}
	defer func() { h.cluster.Publish(busAnswered, conversationID, reply) }()
	it, found, err := h.interactions.GetInteraction(ctx, conversationID, m.InteractionID)
	if err != nil {
		slog.Error("web cluster: load forwarded interaction failed", "conversation_id", conversationID, "interaction_id", m.InteractionID, "error", err)
		reply.Failure = answerFailed
		return
	}
	if !found {
		reply.Failure = answerNotFound
		return
	}
	recorded, wasRecorded, err := h.interactions.RecordInteractionResponse(ctx, conversationID, m.InteractionID, resp)
	switch {
	case errors.Is(err, store.ErrInteractionNotFound):
		reply.Failure = answerNotFound
		return
	case err != nil:
		slog.Error("web cluster: record forwarded answer failed", "conversation_id", conversationID, "interaction_id", m.InteractionID, "error", err)
		reply.Failure = answerFailed
		return
	}
	reply.Status = string(recorded.Status)
	reply.Action = recorded.Response.GetAction()
	if wasRecorded {
		h.applyAnswer(ctx, conversationID, m.UserID, m.Action, it.Renderable, resp, m.Text)
	}
}

// forwardAnswer hands an answer to the turn's owner, which records and applies it.
// It reports false when the owner sends no result in time.
func (h *Handlers) forwardAnswer(ctx context.Context, conversationID string, m answerMessage) (answeredMessage, bool) {
	m.ID = uuid.NewString()
	done := h.clusterState.awaitAnswered(m.ID)
	defer h.clusterState.dropAnswered(m.ID)
	h.cluster.Publish(busAnswer, conversationID, m)
	t := time.NewTimer(answerAckWait)
	defer t.Stop()
	select {
	case reply := <-done:
		return reply, true
	case <-t.C:
		slog.Warn("web cluster: no result from turn owner for answer", "conversation_id", conversationID, "interaction_id", m.InteractionID)
		return answeredMessage{}, false
	case <-ctx.Done():
		return answeredMessage{}, false
	}
}

// runCluster keeps this sidecar's owner rows and watches current until ctx ends.
func (a *WebAdapter) runCluster(ctx context.Context) {
	if a.cluster == nil {
		return
	}
	owners := time.NewTicker(ownerHeartbeat)
	defer owners.Stop()
	reaps := time.NewTicker(orphanReapInterval)
	defer reaps.Stop()
	watches := time.NewTicker(watchRenewInterval)
	defer watches.Stop()
	a.syncOwners(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.turnsChanged:
			a.syncOwners(ctx)
		case <-owners.C:
			a.syncOwners(ctx)
		case <-watches.C:
			a.renewWatches(ctx)
		case <-reaps.C:
			if n, err := a.chatStore.ReapOrphanedTurns(ctx); err != nil {
				slog.Warn("web cluster: reap orphaned turns failed", "error", err)
			} else if n > 0 {
				slog.Info("web cluster: finalized orphaned turns", "count", n)
			}
		}
	}
}

func (a *WebAdapter) syncOwners(ctx context.Context) {
	owned := a.turns.ownedConversations()
	if err := a.chatStore.SyncTurnOwners(ctx, a.cluster.Pod(), owned); err != nil {
		slog.Warn("web cluster: sync turn owners failed", "error", err)
	}
	for _, id := range a.handlers.clusterState.startedTurns(owned) {
		a.cluster.Publish(busTurnStarted, id, turnStartedMessage{})
	}
}

// renewWatches keeps current watches alive, starts one for any connected conversation
// whose turn another sidecar runs, and releases streams whose owner is gone.
func (a *WebAdapter) renewWatches(ctx context.Context) {
	h := a.handlers
	connected := a.connManager.ConnectedConversations()
	if len(connected) == 0 {
		return
	}
	remote, err := h.remoteTurns(ctx)
	if err != nil {
		for _, id := range connected {
			if owner := h.clusterState.watchedOwner(id); owner != "" {
				a.cluster.Publish(busWatch, id, watchMessage{})
				h.clusterState.markWatching(id, owner)
			}
		}
		return
	}
	for _, id := range connected {
		owner, live := remote[id]
		watched := h.clusterState.watchedOwner(id)
		switch {
		case live && watched == owner:
			a.cluster.Publish(busWatch, id, watchMessage{})
			h.clusterState.markWatching(id, owner)
		case live:
			go h.watchRemote(ctx, id, owner)
		case watched != "":
			h.clusterState.stopWatching(id)
			if !a.turns.isStreaming(id) && a.connManager.ReleaseMirrored(id) {
				slog.Info("web cluster: turn owner gone, released streams", "conversation_id", id)
			}
		}
	}
}

// remoteOwner names the other sidecar running the conversation's turn, or "" when this one
// runs it or none does. A lookup failure reads as "", so the request is handled here.
func (h *Handlers) remoteOwner(ctx context.Context, conversationID string) string {
	if h.cluster == nil {
		return ""
	}
	if h.turns != nil && h.turns.isStreaming(conversationID) {
		return ""
	}
	pod, err := h.chatStore.TurnOwner(ctx, conversationID)
	if err != nil {
		slog.Warn("web cluster: turn owner lookup failed", "conversation_id", conversationID, "error", err)
		return ""
	}
	if pod == h.cluster.Pod() {
		return ""
	}
	return pod
}

// streaming reports whether any sidecar is running the conversation's turn.
func (h *Handlers) streaming(ctx context.Context, conversationID string) bool {
	if h.turns != nil && h.turns.isStreaming(conversationID) {
		return true
	}
	return h.remoteOwner(ctx, conversationID) != ""
}

// remoteTurns maps conversations whose turn another sidecar runs to that sidecar.
func (h *Handlers) remoteTurns(ctx context.Context) (map[string]string, error) {
	if h.cluster == nil {
		return nil, nil
	}
	owners, err := h.chatStore.LiveTurnOwners(ctx)
	if err != nil {
		slog.Warn("web cluster: live turn owners lookup failed", "error", err)
		return nil, err
	}
	for id, pod := range owners {
		if pod == h.cluster.Pod() {
			delete(owners, id)
		}
	}
	return owners, nil
}

// watchRemote asks the owner to relay the conversation here and waits briefly for its buffered events.
func (h *Handlers) watchRemote(ctx context.Context, conversationID, owner string) {
	if h.clusterState.watchedOwner(conversationID) == owner {
		return
	}
	done := h.clusterState.awaitReplay(conversationID)
	h.clusterState.markWatching(conversationID, owner)
	h.cluster.Publish(busWatch, conversationID, watchMessage{To: owner, Replay: true})
	t := time.NewTimer(replayWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		slog.Warn("web cluster: no replay from turn owner", "conversation_id", conversationID)
	case <-ctx.Done():
	}
}

// clusterClaim takes the turn across sidecars and reports false when another sidecar holds it.
func (h *Handlers) clusterClaim(ctx context.Context, conversationID string) (bool, error) {
	if h.cluster == nil {
		return true, nil
	}
	ok, err := h.chatStore.ClaimTurnOwner(ctx, conversationID, h.cluster.Pod())
	if err != nil {
		slog.Error("web cluster: claim turn owner failed", "conversation_id", conversationID, "error", err)
		return false, err
	}
	return ok, nil
}

// claimClusterTurn takes the turn across sidecars, writing the refusal when another sidecar holds it.
func (h *Handlers) claimClusterTurn(ctx context.Context, w http.ResponseWriter, conversationID string) bool {
	ok, err := h.clusterClaim(ctx, conversationID)
	if err != nil {
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return false
	}
	if !ok {
		writeTurnInProgress(w)
		return false
	}
	return true
}

// forwardStop asks the owner to stop the turn, and stops it here when the owner doesn't confirm in time.
func (h *Handlers) forwardStop(ctx context.Context, conversationID, owner string, user *pb.User) {
	id := uuid.NewString()
	done := h.clusterState.awaitAck(id)
	defer h.clusterState.dropAck(id)
	h.cluster.Publish(busStop, conversationID, stopMessage{To: owner, ID: id, User: user})
	t := time.NewTimer(stopAckWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		slog.Warn("web cluster: turn owner did not confirm stop, stopping here", "conversation_id", conversationID, "owner", owner)
		h.stopTurn(ctx, conversationID, user)
	case <-ctx.Done():
	}
}
