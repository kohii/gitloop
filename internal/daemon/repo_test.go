package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/kohii/gitloop/internal/config"
)

type committedSyncFakeGit struct {
	*fakeGit
	ahead, behind int
	// ffErr stands in for git's refusal to fast-forward. Real git only
	// refuses when checking out the incoming tree would overwrite something,
	// so a fake that fails while dirty models a genuine collision.
	ffErr     error
	ffCount   int
	pushCount int
}

type checkedOutBranchFakeGit struct {
	*committedSyncFakeGit
	branch string
}

func (f *checkedOutBranchFakeGit) CurrentBranch() (string, error) {
	return f.branch, nil
}

func (f *committedSyncFakeGit) RevListLeftRightCount(string, string) (int, int, error) {
	return f.ahead, f.behind, nil
}

func (f *committedSyncFakeGit) MergeFF(string) error {
	if f.ffErr != nil {
		return f.ffErr
	}
	f.ffCount++
	return nil
}

func (f *committedSyncFakeGit) Merge(string) (bool, error) {
	panic("committed-sync must not run a merge")
}

func (f *committedSyncFakeGit) Push(context.Context, string, string) error {
	f.pushCount++
	return nil
}

// errRefusedFF stands in for git declining to move the checkout forward.
var errRefusedFF = errors.New("local changes would be overwritten by merge")

func committedSyncRepo() config.Repository {
	return config.Repository{
		Path:       "/repo",
		Mode:       config.ModeCommittedSync,
		Remote:     "origin",
		Branch:     "main",
		OnConflict: config.OnConflictBackup,
	}
}

func TestRunFastForwardPhaseNeverCommitsDirtyChanges(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{dirty: true}, ahead: 0, behind: 1, ffErr: errRefusedFF}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, _, needPush := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.BlockedReason != BlockedDirtyBehind {
		t.Errorf("BlockedReason = %q, want %q", result.BlockedReason, BlockedDirtyBehind)
	}
	if result.Err == nil {
		t.Fatal("Err = nil, want dirty working tree error")
	}
	if needPush || git.ffCount != 0 || git.pushCount != 0 || git.commitCount() != 0 {
		t.Errorf("dirty behind phase mutated repository: needPush=%v ff=%d push=%d commits=%d", needPush, git.ffCount, git.pushCount, git.commitCount())
	}
}

func TestRunFastForwardPhasePushesExistingCommitsWithDirtyTree(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{dirty: true}, ahead: 1, behind: 0}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, branch, needPush := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.Err != nil {
		t.Fatalf("Err = %v, want nil", result.Err)
	}
	if branch != "main" || !needPush {
		t.Errorf("branch/needPush = %q/%v, want main/true", branch, needPush)
	}
	if git.commitCount() != 0 || git.ffCount != 0 {
		t.Errorf("phase changed local checkout: commits=%d ff=%d", git.commitCount(), git.ffCount)
	}
}

// TestRunFastForwardPhaseLeavesCommitsUnpushedUnderPullOnly covers a branch
// planCycle saw as behind that is ahead by the time this phase runs, as when
// the user pulls and commits while the cycle waits for the save lock.
func TestRunFastForwardPhaseLeavesCommitsUnpushedUnderPullOnly(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{}, ahead: 1, behind: 0}
	repo := committedSyncRepo()
	repo.Mode, repo.Workflow = "", config.WorkflowPullOnly

	result, _, needPush := runFastForwardPhase(git, repo, discardLogger())

	if result.Err != nil || result.BlockedReason != "" || needPush {
		t.Errorf("ahead result = err:%v reason:%q needPush:%v, want nil/empty/false", result.Err, result.BlockedReason, needPush)
	}
}

func TestRunFastForwardPhaseFastForwardsCleanTree(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{}, ahead: 0, behind: 1}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, _, needPush := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.Err != nil || needPush || git.ffCount != 1 {
		t.Errorf("clean behind result = err:%v needPush:%v ff:%d, want nil/false/1", result.Err, needPush, git.ffCount)
	}
}

// TestRunFastForwardPhaseFastForwardsOverADirtyTree pins the point of
// leaving the decision to git: uncommitted work no longer pre-empts the
// fast-forward, so a checkout stays current while unrelated files are edited.
func TestRunFastForwardPhaseFastForwardsOverADirtyTree(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{dirty: true}, ahead: 0, behind: 1}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, _, needPush := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.Err != nil || result.BlockedReason != "" {
		t.Fatalf("result = err:%v reason:%q, want nil/empty", result.Err, result.BlockedReason)
	}
	if git.ffCount != 1 {
		t.Errorf("ffCount = %d, want 1: a dirty tree git is willing to fast-forward must not block", git.ffCount)
	}
	if needPush || git.commitCount() != 0 {
		t.Errorf("phase overreached: needPush=%v commits=%d", needPush, git.commitCount())
	}
}

// TestRunFastForwardPhaseLeavesACleanTreeRefusalUnclassified keeps the
// dirty-working-tree status honest: a fast-forward that fails for some other
// reason must surface the git error rather than blame the user's edits.
func TestRunFastForwardPhaseLeavesACleanTreeRefusalUnclassified(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{}, ahead: 0, behind: 1, ffErr: errRefusedFF}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, _, _ := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.Err == nil {
		t.Fatal("Err = nil, want the underlying fast-forward failure")
	}
	if result.BlockedReason != "" {
		t.Errorf("BlockedReason = %q, want empty on a clean tree", result.BlockedReason)
	}
}

func TestRunFastForwardPhaseRefusesDivergedHistory(t *testing.T) {
	git := &committedSyncFakeGit{fakeGit: &fakeGit{}, ahead: 1, behind: 1}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, _, needPush := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.BlockedReason != BlockedDiverged || result.Err == nil {
		t.Errorf("diverged result = reason:%q err:%v, want blocked error", result.BlockedReason, result.Err)
	}
	if needPush || git.ffCount != 0 || git.pushCount != 0 || git.commitCount() != 0 {
		t.Errorf("diverged phase mutated repository: needPush=%v ff=%d push=%d commits=%d", needPush, git.ffCount, git.pushCount, git.commitCount())
	}
}

func TestRunFastForwardPhaseRefusesDifferentCheckedOutBranch(t *testing.T) {
	git := &checkedOutBranchFakeGit{
		committedSyncFakeGit: &committedSyncFakeGit{fakeGit: &fakeGit{}, ahead: 0, behind: 1},
		branch:               "feature",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, branch, needPush := runFastForwardPhase(git, committedSyncRepo(), logger)

	if result.Err == nil || branch != "" || needPush {
		t.Errorf("branch mismatch result = err:%v branch:%q needPush:%v, want error/no branch/no push", result.Err, branch, needPush)
	}
	if git.ffCount != 0 || git.pushCount != 0 {
		t.Errorf("branch mismatch phase mutated repository: ff=%d push=%d", git.ffCount, git.pushCount)
	}
}

type committedSyncLoopFakeGit struct {
	*committedSyncFakeGit
	pushed chan struct{}
}

func (f *committedSyncLoopFakeGit) Push(ctx context.Context, remote, branch string) error {
	if err := f.committedSyncFakeGit.Push(ctx, remote, branch); err != nil {
		return err
	}
	select {
	case f.pushed <- struct{}{}:
	default:
	}
	return nil
}

func TestRunRepoLoopCommittedSyncDoesNotCommitWorkingTree(t *testing.T) {
	dir := t.TempDir()
	statusPath := filepath.Join(t.TempDir(), "status.json")
	git := &committedSyncLoopFakeGit{
		committedSyncFakeGit: &committedSyncFakeGit{
			fakeGit: &fakeGit{dirty: true},
			ahead:   1,
		},
		pushed: make(chan struct{}, 1),
	}
	repo := committedSyncRepo()
	repo.Path = dir
	repo.FetchInterval = time.Hour
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder, err := newStatusRecorder(statusPath)
	if err != nil {
		t.Fatalf("newStatusRecorder: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runWatchedLoop(ctx, git, repo, nil, "test-host", logger, recorder) }()

	select {
	case <-git.pushed:
	case <-time.After(2 * time.Second):
		t.Fatal("committed-sync startup cycle did not push existing commit")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runRepoLoop returned error after cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runRepoLoop did not shut down")
	}
	if got := git.commitCount(); got != 0 {
		t.Fatalf("commit count = %d, want 0", got)
	}
}
