package memory

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// appendedPlan summarizes the first two of the frame's messages and accepts
// what is appended after it.
func appendedPlan(frame ContentFrame) ContentCompactionPlan {
	refs := frameRefs(frame)
	return ContentCompactionPlan{
		MutationID: uuid.NewString(), DomainID: frame.DomainID, BeforeState: frame.StateToken,
		SummaryInputs: refs[:2], Retained: refs[2:], Summary: "summary of the first two",
		AllowAppended: true, BeforeSummary: frame.Summary, BeforeEntries: len(frame.Entries),
	}
}

func appendedSource(t *testing.T) (*JSONLStore, string, ContentFrame) {
	t.Helper()
	s, err := NewJSONLStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "sk_v1_appended_compaction"
	for range 6 {
		if err = s.AddMessage(t.Context(), key, "user", "same"); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.SetSummary(t.Context(), key, "earlier summary"); err != nil {
		t.Fatal(err)
	}
	return s, key, initializedContent(t, s, key)
}

func TestContentCompactionKeepsMessagesAppendedAfterItsFrame(t *testing.T) {
	s, key, frame := appendedSource(t)
	for _, content := range []string{"next question", "next answer"} {
		if err := s.AddMessage(t.Context(), key, "user", content); err != nil {
			t.Fatal(err)
		}
	}
	current, err := s.ReadHistoryContentFrame(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	plan := appendedPlan(frame)
	transition, err := s.CommitHistoryCompaction(t.Context(), key, plan)
	if err != nil {
		t.Fatal("messages appended at the end refused the summary", err)
	}
	refs := frameRefs(current)
	if transition.BeforeState != current.StateToken || !slices.Equal(transition.Dropped, refs[:2]) ||
		!slices.Equal(transition.Retained, refs[2:]) {
		t.Fatal("transition does not start at the state it replaced", transition)
	}
	after, err := s.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || after.Summary != plan.Summary || !slices.Equal(frameRefs(after), refs[2:]) ||
		after.Entries[4].Message.Content != "next question" || after.Entries[5].Message.Content != "next answer" {
		t.Fatal("compaction lost or moved an appended message", after, err)
	}
	before, err := s.ReadHistoryCompactionFrame(t.Context(), key, plan.MutationID, ContentBefore)
	if err != nil || !slices.Equal(frameRefs(before), refs) || before.Summary != frame.Summary {
		t.Fatal("archived preimage misses the appended messages", before, err)
	}
	replayed, err := s.CommitHistoryCompaction(t.Context(), key, plan)
	if err != nil || replayed.AfterState != transition.AfterState {
		t.Fatal("same plan did not replay its committed result", replayed, err)
	}
}

func TestContentCompactionRefusesAPlanThatLeavesOutAMessageItsFrameHad(t *testing.T) {
	s, key, frame := appendedSource(t)
	plan := appendedPlan(frame)
	plan.Retained = plan.Retained[:1]
	if _, err := s.CommitHistoryCompaction(t.Context(), key, plan); !errors.Is(err, ErrContentStateChanged) {
		t.Fatal("a message missing from the plan passed for an appended one", err)
	}
}

func TestContentCompactionAllowingAppendsRefusesAnyOtherChange(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *JSONLStore, string, *ContentCompactionPlan){
		"summary replaced": func(t *testing.T, s *JSONLStore, key string, _ *ContentCompactionPlan) {
			if err := s.SetSummary(t.Context(), key, "newer summary"); err != nil {
				t.Fatal(err)
			}
		},
		"kept messages removed, then appended": func(t *testing.T, s *JSONLStore, key string, _ *ContentCompactionPlan) {
			history, err := s.GetHistory(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.SetHistory(t.Context(), key, history[:2]); err != nil {
				t.Fatal(err)
			}
		},
		"plan has another revision of a summarized message": func(_ *testing.T, _ *JSONLStore, _ string, plan *ContentCompactionPlan) {
			plan.SummaryInputs[0].RevisionID = uuid.NewString()
		},
		"plan has another revision of a kept message": func(_ *testing.T, _ *JSONLStore, _ string, plan *ContentCompactionPlan) {
			plan.Retained[0].RevisionID = uuid.NewString()
		},
		"appends not allowed": func(_ *testing.T, _ *JSONLStore, _ string, plan *ContentCompactionPlan) {
			plan.AllowAppended = false
		},
		"plan leaves out kept messages": func(_ *testing.T, _ *JSONLStore, _ string, plan *ContentCompactionPlan) {
			plan.Retained = plan.Retained[:1]
		},
		"plan leaves out kept messages, which are removed": func(
			t *testing.T, s *JSONLStore, key string, plan *ContentCompactionPlan,
		) {
			history, err := s.GetHistory(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.SetHistory(t.Context(), key, history[:3]); err != nil {
				t.Fatal(err)
			}
			plan.Retained = plan.Retained[:1]
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, key, frame := appendedSource(t)
			plan := appendedPlan(frame)
			change(t, s, key, &plan)
			if err := s.AddMessage(t.Context(), key, "user", "next question"); err != nil {
				t.Fatal(err)
			}
			before, err := s.ReadHistoryContentFrame(t.Context(), key)
			if err != nil || before.IdentityStatus != ContentIdentityKnown {
				t.Fatal("fixture lost the content identity", before.IdentityStatus, err)
			}
			if _, err = s.CommitHistoryCompaction(t.Context(), key, plan); !errors.Is(err, ErrContentStateChanged) {
				t.Fatal("a stale summary was committed", err)
			}
			after, err := s.ReadHistoryContentFrame(t.Context(), key)
			if err != nil || after.StateToken != before.StateToken || after.Summary != before.Summary ||
				len(after.Entries) != len(before.Entries) {
				t.Fatal("refused compaction changed the session", after, err)
			}
		})
	}
}
