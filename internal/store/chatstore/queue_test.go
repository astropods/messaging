package chatstore

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/astropods/messaging/internal/testpg"
)

func queueStores(t *testing.T) map[string]*Store {
	t.Helper()
	lite, err := Open(filepath.Join(t.TempDir(), "chat.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = lite.Close() })
	stores := map[string]*Store{"sqlite": lite}
	if testpg.Enabled() {
		stores["postgres"] = openPostgresTestStore(t, newPostgresTestDatabase(t))
	}
	return stores
}

func seedQueueConversation(t *testing.T, st *Store, conversationID string) {
	t.Helper()
	if _, err := st.EnsureForSend(t.Context(), conversationID, "user-1", "t"); err != nil {
		t.Fatal(err)
	}
}

func TestTheQueueDispatchesSteersFirstThenQueuedInOrder(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := st.EnsureForSend(ctx, "conv-1", "user-1", "t"); err != nil {
				t.Fatal(err)
			}
			for _, m := range []QueuedMessage{
				{Lane: LaneQueue, Content: "q1"},
				{Lane: LaneSteer, Content: "s1"},
				{Lane: LaneQueue, Content: "q2"},
			} {
				m.ConversationID, m.UserID = "conv-1", "user-1"
				if _, err := st.Enqueue(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			for {
				m, ok, err := st.PopQueued(ctx, "conv-1", "", false)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
				got = append(got, m.Content)
			}
			want := []string{"s1", "q1", "q2"}
			if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
				t.Fatalf("dispatch order = %v, want %v", got, want)
			}
		})
	}
}

func TestAForwardedSteerCannotBeRemovedOrChanged(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			m, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Lane: LaneSteer, Content: "s"})
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := st.SetQueuedForwarded(ctx, "conv-1", m.ID, true); err != nil || !ok {
				t.Fatalf("forward = %v, %v, want marked", ok, err)
			}
			if ok, _ := st.SetQueuedForwarded(ctx, "conv-1", m.ID, true); ok {
				t.Fatal("forwarding a held steer again reported a change, so a caller could forward it twice")
			}
			if removed, err := st.RemoveQueued(ctx, "conv-1", "user-2", m.ID); err != nil || removed {
				t.Fatalf("another user's remove = %v, %v, want not removed and no error", removed, err)
			}
			if _, err := st.RemoveQueued(ctx, "conv-1", "user-1", m.ID); !errors.Is(err, ErrQueuedForwarded) {
				t.Fatalf("remove err = %v, want ErrQueuedForwarded", err)
			}
			if _, err := st.UpdateQueued(ctx, "conv-1", "user-1", m.ID, "x", "", ""); !errors.Is(err, ErrQueuedForwarded) {
				t.Fatalf("update err = %v, want ErrQueuedForwarded", err)
			}
			if err := st.ClearForwarded(ctx, "conv-1"); err != nil {
				t.Fatal(err)
			}
			if removed, err := st.RemoveQueued(ctx, "conv-1", "user-1", m.ID); err != nil || !removed {
				t.Fatalf("remove after clear = %v, %v, want removed", removed, err)
			}
		})
	}
}

func TestTheQueuePauseIsKeptPerConversation(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			for _, c := range []string{"conv-1", "conv-2"} {
				if _, err := st.EnsureForSend(ctx, c, "user-1", "t"); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.SetQueuePaused(ctx, "conv-1", true); err != nil {
				t.Fatal(err)
			}
			if p, err := st.QueuePaused(ctx, "conv-1"); err != nil || !p {
				t.Fatalf("conv-1 paused = %v, %v, want paused", p, err)
			}
			if p, err := st.QueuePaused(ctx, "conv-2"); err != nil || p {
				t.Fatalf("conv-2 paused = %v, %v, want not paused by conv-1's stop", p, err)
			}
		})
	}
}

func TestEnqueueRefusesPastTheLimit(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			for i := 0; i < MaxQueuedPerConversation; i++ {
				if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Content: "m"}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Content: "m"}); !errors.Is(err, ErrQueueFull) {
				t.Fatalf("err = %v, want ErrQueueFull", err)
			}
		})
	}
}

func TestTheNextPopSkipsAHeldSteerButItsOutcomePopsItByID(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			held, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Lane: LaneSteer, Content: "held"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Lane: LaneSteer, Content: "next"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.SetQueuedForwarded(ctx, "conv-1", held.ID, true); err != nil {
				t.Fatal(err)
			}
			m, ok, err := st.PopQueued(ctx, "conv-1", "", true)
			if err != nil || !ok || m.Content != "next" {
				t.Fatalf("next pop = %q, %v, %v, want the waiting steer, not the one the agent holds", m.Content, ok, err)
			}
			if _, ok, _ := st.PopQueued(ctx, "conv-1", "", false); ok {
				t.Fatal("next pop took the held steer, so it would run twice")
			}
			if m, ok, err := st.PopQueued(ctx, "conv-1", held.ID, false); err != nil || !ok || m.ID != held.ID {
				t.Fatalf("pop by id = %v, %v, want the held steer for its delivered outcome", ok, err)
			}
		})
	}
}

func TestDeletingAConversationDropsItsQueue(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := st.EnsureForSend(ctx, "conv-1", "user-1", "t"); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Content: "m"}); err != nil {
				t.Fatal(err)
			}
			if _, deleted, err := st.SoftDelete(ctx, "conv-1", "user-1"); err != nil || !deleted {
				t.Fatalf("soft delete = %v, %v", deleted, err)
			}
			if items, err := st.ListQueued(ctx, "conv-1"); err != nil || len(items) != 0 {
				t.Fatalf("queue after delete = %d items, %v, want none to dispatch into a deleted chat", len(items), err)
			}
		})
	}
}

func TestARestoredMessageWaitsInItsOriginalPlace(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			for _, c := range []string{"q1", "q2"} {
				if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Content: c}); err != nil {
					t.Fatal(err)
				}
			}
			first, _, err := st.PopQueued(ctx, "conv-1", "", false)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.RestoreQueued(ctx, first); err != nil {
				t.Fatal(err)
			}
			items, err := st.ListQueued(ctx, "conv-1")
			if err != nil || len(items) != 2 || items[0].Content != "q1" || items[0].ID != first.ID {
				t.Fatalf("queue after restore = %+v, %v, want q1 back at the head with its id", items, err)
			}
		})
	}
}

func TestARestoredMessageStaysAheadOfOneSentWhileItWasDispatching(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Content: "q1"}); err != nil {
				t.Fatal(err)
			}
			first, _, err := st.PopQueued(ctx, "conv-1", "", false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Content: "q2"}); err != nil {
				t.Fatal(err)
			}
			if err := st.RestoreQueued(ctx, first); err != nil {
				t.Fatal(err)
			}
			items, err := st.ListQueued(ctx, "conv-1")
			if err != nil || len(items) != 2 || items[0].Content != "q1" || items[0].Seq == items[1].Seq {
				t.Fatalf("queue = %+v, %v, want q1 first with its own seq after the queue emptied during its dispatch", items, err)
			}
		})
	}
}

func TestADeletedChatTakesNoWaitingMessages(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Content: "m"}); err != nil {
				t.Fatal(err)
			}
			popped, _, err := st.PopQueued(ctx, "conv-1", "", false)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.SoftDelete(ctx, "conv-1", "user-1"); err != nil {
				t.Fatal(err)
			}
			if err := st.RestoreQueued(ctx, popped); !errors.Is(err, ErrQueueConversationGone) {
				t.Fatalf("restore err = %v, want ErrQueueConversationGone so a failed dispatch leaves nothing in a deleted chat", err)
			}
			if _, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Content: "late"}); !errors.Is(err, ErrQueueConversationGone) {
				t.Fatalf("enqueue err = %v, want ErrQueueConversationGone", err)
			}
			if items, _ := st.ListQueued(ctx, "conv-1"); len(items) != 0 {
				t.Fatalf("queue = %d items, want none", len(items))
			}
		})
	}
}

func TestUpdatingAWaitingMessageReplacesWhatRuns(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			m, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Content: "draft", Model: "m1"})
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := st.UpdateQueued(ctx, "conv-1", "user-1", m.ID, "final", `[{"key":"k"}]`, "m2"); err != nil || !ok {
				t.Fatalf("update = %v, %v", ok, err)
			}
			if ok, _ := st.UpdateQueued(ctx, "conv-1", "user-2", m.ID, "theirs", "", ""); ok {
				t.Fatal("another user replaced the message")
			}
			got, _, err := st.PopQueued(ctx, "conv-1", "", false)
			if err != nil || got.Content != "final" || got.AttachmentsJSON != `[{"key":"k"}]` || got.Model != "m2" {
				t.Fatalf("popped = %+v, %v, want the replaced content, attachments and model", got, err)
			}
		})
	}
}

func TestOnlyASteerCanBeHeldByTheAgent(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			seedQueueConversation(t, st, "conv-1")
			m, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "u", Lane: LaneQueue, Content: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if ok, _ := st.SetQueuedForwarded(ctx, "conv-1", m.ID, true); ok {
				t.Fatal("a queue-lane message was marked as held, so the next pop would skip it")
			}
		})
	}
}
