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
			m, err := st.Enqueue(ctx, QueuedMessage{ConversationID: "conv-1", UserID: "user-1", Lane: LaneSteer, Content: "s"})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SetQueuedForwarded(ctx, "conv-1", m.ID, true); err != nil {
				t.Fatal(err)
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
			if p, _ := st.QueuePaused(ctx, "conv-1"); !p {
				t.Fatal("conv-1 not paused")
			}
			if p, _ := st.QueuePaused(ctx, "conv-2"); p {
				t.Fatal("conv-2 paused by conv-1's stop")
			}
		})
	}
}

func TestEnqueueRefusesPastTheLimit(t *testing.T) {
	for name, st := range queueStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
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
