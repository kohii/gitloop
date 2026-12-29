package daemon

import (
	"testing"

	"github.com/kohii/gitloop/internal/config"
	"github.com/kohii/gitloop/internal/statemachine"
)

func upstreamAt(state statemachine.RelativeState) *statemachine.RelativeState {
	return &state
}

func TestPlanCycle(t *testing.T) {
	cases := []struct {
		name        string
		workflow    config.WorkflowType
		obs         cycleObservation
		want        cycleIntent
		wantBlocked string
	}{
		// A repository with no remote, and one whose fetch just failed, look
		// the same from here: no upstream to classify against, so the only
		// work left is preserving local edits.
		{
			name:     "no upstream data and a clean tree has nothing to do",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{},
			want:     intentNothingToDo,
		},
		{
			name:     "no upstream data still commits a dirty tree",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Dirty: true},
			want:     intentMutate,
		},

		{
			name:     "auto-commit: clean and in sync is the common no-op",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Upstream: upstreamAt(statemachine.Equal)},
			want:     intentNothingToDo,
		},
		{
			name:     "auto-commit: dirty and in sync commits",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Equal)},
			want:     intentMutate,
		},
		{
			name:     "auto-commit: clean and ahead only needs a push",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Upstream: upstreamAt(statemachine.Ahead)},
			want:     intentPush,
		},
		{
			name:     "auto-commit: dirty and ahead commits first",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Ahead)},
			want:     intentMutate,
		},
		{
			name:     "auto-commit: behind writes the incoming commits into the tree",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Upstream: upstreamAt(statemachine.Behind)},
			want:     intentMutate,
		},
		{
			name:     "auto-commit: diverged merges",
			workflow: config.WorkflowAutoCommitSync,
			obs:      cycleObservation{Upstream: upstreamAt(statemachine.Diverged)},
			want:     intentMutate,
		},

		// A committed-sync repository never stages anything, so a dirty tree
		// on its own is not work — it is the user's business.
		{
			name:     "committed-sync: dirty and in sync is still a no-op",
			workflow: config.WorkflowCommittedSync,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Equal)},
			want:     intentNothingToDo,
		},
		{
			name:     "committed-sync: dirty and ahead pushes without touching the tree",
			workflow: config.WorkflowCommittedSync,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Ahead)},
			want:     intentPush,
		},
		{
			name:     "committed-sync: behind attempts the fast-forward",
			workflow: config.WorkflowCommittedSync,
			obs:      cycleObservation{Upstream: upstreamAt(statemachine.Behind)},
			want:     intentMutate,
		},
		{
			name:     "committed-sync: dirty and behind still attempts the fast-forward",
			workflow: config.WorkflowCommittedSync,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Behind)},
			want:     intentMutate,
		},
		{
			name:        "committed-sync: diverged is blocked, not merged",
			workflow:    config.WorkflowCommittedSync,
			obs:         cycleObservation{Upstream: upstreamAt(statemachine.Diverged)},
			want:        intentBlocked,
			wantBlocked: BlockedDiverged,
		},

		{
			name:     "pull-only: ahead is a normal state, not work",
			workflow: config.WorkflowPullOnly,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Ahead)},
			want:     intentNothingToDo,
		},
		{
			name:     "pull-only: dirty and behind attempts the fast-forward",
			workflow: config.WorkflowPullOnly,
			obs:      cycleObservation{Dirty: true, Upstream: upstreamAt(statemachine.Behind)},
			want:     intentMutate,
		},
		{
			name:        "pull-only: diverged is blocked, not merged",
			workflow:    config.WorkflowPullOnly,
			obs:         cycleObservation{Upstream: upstreamAt(statemachine.Diverged)},
			want:        intentBlocked,
			wantBlocked: BlockedDiverged,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := planCycle(config.Repository{Workflow: tc.workflow}, tc.obs)
			if got.Intent != tc.want {
				t.Errorf("planCycle() intent = %s, want %s", got.Intent, tc.want)
			}
			if got.BlockedReason != tc.wantBlocked {
				t.Errorf("planCycle() blocked reason = %q, want %q", got.BlockedReason, tc.wantBlocked)
			}
		})
	}
}
