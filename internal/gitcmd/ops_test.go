package gitcmd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// requireGit skips the test if the system git binary isn't available (it is
// expected to be, since gitloop shells out to it in production too).
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}
}

func initRepo(t *testing.T, dir string) *Runner {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "gitloop test")
	return New(dir)
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestAddAllAndCommit(t *testing.T) {
	requireGit(t)
	dir := t.TempDir()
	r := initRepo(t, dir)

	writeFile(t, dir, "a.md", "hello\n")
	if err := r.AddAll(); err != nil {
		t.Fatalf("AddAll: %v", err)
	}
	if err := r.Commit("test commit"); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	entries, err := r.StatusPorcelain()
	if err != nil {
		t.Fatalf("StatusPorcelain: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("StatusPorcelain after commit = %#v, want empty", entries)
	}
}

func TestRemoteNames(t *testing.T) {
	requireGit(t)
	dir := t.TempDir()
	r := initRepo(t, dir)

	remotes, err := r.RemoteNames()
	if err != nil {
		t.Fatalf("RemoteNames without remotes: %v", err)
	}
	if len(remotes) != 0 {
		t.Fatalf("RemoteNames without remotes = %v, want empty", remotes)
	}

	runIn(t, dir, "remote", "add", "origin", "https://example.com/repo.git")
	remotes, err = r.RemoteNames()
	if err != nil {
		t.Fatalf("RemoteNames with origin: %v", err)
	}
	if got := strings.Join(remotes, ","); got != "origin" {
		t.Errorf("RemoteNames with origin = %q, want origin", got)
	}
}

func TestFetchAndRevListLeftRightCount(t *testing.T) {
	requireGit(t)

	remoteDir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", "--bare", "-b", "main", remoteDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}

	localDir := t.TempDir()
	local := initRepo(t, localDir)
	writeFile(t, localDir, "a.md", "hello\n")
	if err := local.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := local.Commit("initial"); err != nil {
		t.Fatal(err)
	}
	runIn(t, localDir, "remote", "add", "origin", remoteDir)
	runIn(t, localDir, "push", "-q", "origin", "main")

	// A second clone pushes a commit that local doesn't have.
	otherDir := t.TempDir()
	runIn(t, "", "clone", "-q", remoteDir, otherDir)
	runIn(t, otherDir, "config", "user.email", "test@example.com")
	runIn(t, otherDir, "config", "user.name", "gitloop test")
	writeFile(t, otherDir, "b.md", "from other\n")
	runIn(t, otherDir, "add", "-A")
	runIn(t, otherDir, "commit", "-q", "-m", "other change")
	runIn(t, otherDir, "push", "-q", "origin", "main")

	if err := local.Fetch(context.Background(), "origin"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	ahead, behind, err := local.RevListLeftRightCount("main", "origin/main")
	if err != nil {
		t.Fatalf("RevListLeftRightCount: %v", err)
	}
	if ahead != 0 || behind != 1 {
		t.Fatalf("RevListLeftRightCount = (%d, %d), want (0, 1)", ahead, behind)
	}

	if err := local.MergeFF("origin/main"); err != nil {
		t.Fatalf("MergeFF: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localDir, "b.md")); err != nil {
		t.Errorf("expected b.md to exist after fast-forward merge: %v", err)
	}
}

// TestFetchDoesNotWriteFetchHead pins the one thing that keeps a background
// fetch from breaking the user's own `git pull` in the same checkout: the
// daemon must not touch FETCH_HEAD, which pull rewrites non-atomically and
// then reads back (see Fetch).
func TestFetchDoesNotWriteFetchHead(t *testing.T) {
	requireGit(t)

	remoteDir := t.TempDir()
	runIn(t, "", "init", "-q", "--bare", "-b", "main", remoteDir)

	localDir := t.TempDir()
	local := initRepo(t, localDir)
	writeFile(t, localDir, "a.md", "hello\n")
	if err := local.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := local.Commit("initial"); err != nil {
		t.Fatal(err)
	}
	runIn(t, localDir, "remote", "add", "origin", remoteDir)
	runIn(t, localDir, "push", "-q", "origin", "main")

	if err := local.Fetch(context.Background(), "origin"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	if _, err := os.Stat(filepath.Join(localDir, ".git", "FETCH_HEAD")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected Fetch to leave .git/FETCH_HEAD unwritten, stat error = %v", err)
	}
	// The remote-tracking ref is what the fetch is actually for, so prove it
	// still lands without FETCH_HEAD — runOut fails the test if it doesn't.
	runOut(t, localDir, "rev-parse", "refs/remotes/origin/main")
}

// behindRepo builds a repository on main, one commit behind a local
// "upstream" branch that rewrites upstreamFile.
func behindRepo(t *testing.T, dir, upstreamFile string) *Runner {
	t.Helper()
	r := initRepo(t, dir)
	writeFile(t, dir, "a.md", "a base\n")
	writeFile(t, dir, "b.md", "b base\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("base"); err != nil {
		t.Fatal(err)
	}

	runIn(t, dir, "checkout", "-q", "-b", "upstream")
	writeFile(t, dir, upstreamFile, "upstream\n")
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-q", "-m", "upstream change")
	runIn(t, dir, "checkout", "-q", "main")
	return r
}

// TestMergeFFSucceedsWithUnrelatedLocalChanges pins the git behavior that
// lets committed-sync attempt a fast-forward over a dirty working tree: only
// the paths the incoming commits rewrite are in the way.
func TestMergeFFSucceedsWithUnrelatedLocalChanges(t *testing.T) {
	requireGit(t)

	dir := t.TempDir()
	r := behindRepo(t, dir, "b.md")
	writeFile(t, dir, "a.md", "a uncommitted\n")

	if err := r.MergeFF("upstream"); err != nil {
		t.Fatalf("MergeFF with an unrelated dirty file: %v", err)
	}
	if got := readFile(t, dir, "b.md"); got != "upstream\n" {
		t.Errorf("b.md = %q, want the upstream content", got)
	}
	if got := readFile(t, dir, "a.md"); got != "a uncommitted\n" {
		t.Errorf("a.md = %q, want the uncommitted content preserved", got)
	}
}

// TestMergeFFRefusesToOverwriteLocalChanges is the other half of that
// contract, and the reason no pre-flight check is needed: git turns the
// merge down without having written anything.
func TestMergeFFRefusesToOverwriteLocalChanges(t *testing.T) {
	requireGit(t)

	dir := t.TempDir()
	r := behindRepo(t, dir, "a.md")
	writeFile(t, dir, "a.md", "uncommitted\n")

	if err := r.MergeFF("upstream"); err == nil {
		t.Fatal("MergeFF() = nil, want a refusal to overwrite local changes")
	}
	if got := readFile(t, dir, "a.md"); got != "uncommitted\n" {
		t.Errorf("a.md = %q, want the uncommitted content left alone", got)
	}
}

// TestMergeFFIgnoresConfiguredAutostash guards the refusal above against a
// user's own git config. With autostash left on, git stashes, fast-forwards,
// fails to unstash, and still exits 0 — handing a daemon a "successful" merge
// whose working tree is full of conflict markers.
func TestMergeFFIgnoresConfiguredAutostash(t *testing.T) {
	requireGit(t)

	for key, value := range map[string]string{
		"merge.autostash":          "true",
		"branch.main.mergeOptions": "--autostash",
	} {
		t.Run(key, func(t *testing.T) {
			dir := t.TempDir()
			r := behindRepo(t, dir, "a.md")
			runIn(t, dir, "config", key, value)
			writeFile(t, dir, "a.md", "uncommitted\n")

			if err := r.MergeFF("upstream"); err == nil {
				t.Fatalf("MergeFF() = nil, want the refusal to survive %s", key)
			}
			if got := readFile(t, dir, "a.md"); got != "uncommitted\n" {
				t.Errorf("a.md = %q, want the uncommitted content left alone", got)
			}
			if got := strings.TrimSpace(runOut(t, dir, "stash", "list")); got != "" {
				t.Errorf("stash list = %q, want no stash entry left behind", got)
			}
		})
	}
}

func TestMergeReportsConflict(t *testing.T) {
	requireGit(t)

	dir := t.TempDir()
	r := initRepo(t, dir)
	writeFile(t, dir, "a.md", "base\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("base"); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "branch", "upstream")

	// Local branch diverges.
	writeFile(t, dir, "a.md", "local change\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("local change"); err != nil {
		t.Fatal(err)
	}

	// upstream branch diverges too, in a conflicting way.
	runIn(t, dir, "checkout", "-q", "upstream")
	writeFile(t, dir, "a.md", "upstream change\n")
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-q", "-m", "upstream change")
	runIn(t, dir, "checkout", "-q", "main")

	conflict, err := r.Merge("upstream")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !conflict {
		t.Fatalf("Merge() conflict = false, want true")
	}

	files, err := r.ConflictedFiles()
	if err != nil {
		t.Fatalf("ConflictedFiles: %v", err)
	}
	if len(files) != 1 || files[0] != "a.md" {
		t.Fatalf("ConflictedFiles = %v, want [a.md]", files)
	}

	if stages, err := r.ConflictStages("a.md"); err != nil || !slices.Equal(stages, []int{1, 2, 3}) {
		t.Errorf("ConflictStages(a.md) = %v, err=%v, want [1 2 3]: both sides modified a file that has a common ancestor", stages, err)
	}

	// During a merge (unlike a rebase) "ours" (stage 2) is the local branch
	// and "theirs" (stage 3) is the branch being merged in.
	if content, ok, err := r.ShowStage(2, "a.md"); err != nil || !ok || content != "local change\n" {
		t.Errorf("ShowStage(2, a.md) = %q, ok=%v err=%v, want \"local change\\n\", ok", content, ok, err)
	}
	if content, ok, err := r.ShowStage(3, "a.md"); err != nil || !ok || content != "upstream change\n" {
		t.Errorf("ShowStage(3, a.md) = %q, ok=%v err=%v, want \"upstream change\\n\", ok", content, ok, err)
	}

	if err := r.CheckoutTheirs("a.md"); err != nil {
		t.Fatalf("CheckoutTheirs: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.md")); err != nil || string(got) != "upstream change\n" {
		t.Errorf("a.md after CheckoutTheirs = %q, err=%v, want \"upstream change\\n\"", got, err)
	}

	if err := r.MergeAbort(); err != nil {
		t.Fatalf("MergeAbort: %v", err)
	}
	entries, err := r.StatusPorcelain()
	if err != nil {
		t.Fatalf("StatusPorcelain: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("StatusPorcelain after MergeAbort = %#v, want clean", entries)
	}
}

// TestIncomingDeleteResolvedByRemovePath pins the git behavior that makes
// RemovePath necessary: when the incoming side deleted the file, there is no
// stage 3, `git checkout --theirs` fails outright, and only removing the path
// settles the conflict so the merge can be committed.
func TestIncomingDeleteResolvedByRemovePath(t *testing.T) {
	requireGit(t)

	dir := t.TempDir()
	r := initRepo(t, dir)
	writeFile(t, dir, "a.md", "base\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("base"); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "branch", "upstream")

	// Local edits the file.
	writeFile(t, dir, "a.md", "base\nlocal change\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("local change"); err != nil {
		t.Fatal(err)
	}

	// Upstream deletes it.
	runIn(t, dir, "checkout", "-q", "upstream")
	runIn(t, dir, "rm", "-q", "a.md")
	runIn(t, dir, "commit", "-q", "-m", "delete a.md")
	runIn(t, dir, "checkout", "-q", "main")

	conflict, err := r.Merge("upstream")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !conflict {
		t.Fatalf("Merge() conflict = false, want true")
	}

	if stages, err := r.ConflictStages("a.md"); err != nil || !slices.Equal(stages, []int{1, 2}) {
		t.Fatalf("ConflictStages(a.md) = %v, err=%v, want [1 2]: the incoming side has no version", stages, err)
	}
	if _, ok, err := r.ShowStage(3, "a.md"); ok || err != nil {
		t.Errorf("ShowStage(3, a.md) ok = %v, err = %v, want false, nil", ok, err)
	}
	if err := r.CheckoutTheirs("a.md"); err == nil {
		t.Error("CheckoutTheirs on an incoming delete succeeded, want an error: this is why RemovePath exists")
	}

	if err := r.RemovePath("a.md"); err != nil {
		t.Fatalf("RemovePath: %v", err)
	}
	files, err := r.ConflictedFiles()
	if err != nil {
		t.Fatalf("ConflictedFiles: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("ConflictedFiles after RemovePath = %v, want none: the conflict must be resolved", files)
	}
	if err := r.Commit("merge upstream deletion"); err != nil {
		t.Fatalf("Commit after RemovePath: %v", err)
	}
	if r.hasMergeInProgress() {
		t.Error("merge still in progress after commit, want it completed")
	}
	if _, err := os.Stat(filepath.Join(dir, "a.md")); !os.IsNotExist(err) {
		t.Errorf("a.md still on disk (err=%v), want it removed with the upstream deletion", err)
	}
}

// TestLocalDeleteResolvedByCheckoutTheirs is the mirror of
// TestIncomingDeleteResolvedByRemovePath: the local side deleted the file and
// upstream modified it. Here `git checkout --theirs` does work — even though
// the file is absent from the working tree — so the ordinary accept-upstream
// path applies. Pinned with real git because the whole modify/delete bug came
// from a fake whose CheckoutTheirs always succeeded.
func TestLocalDeleteResolvedByCheckoutTheirs(t *testing.T) {
	requireGit(t)

	dir := t.TempDir()
	r := initRepo(t, dir)
	writeFile(t, dir, "a.md", "base\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("base"); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "branch", "upstream")

	// Local deletes the file.
	runIn(t, dir, "rm", "-q", "a.md")
	if err := r.Commit("delete a.md locally"); err != nil {
		t.Fatal(err)
	}

	// Upstream edits it.
	runIn(t, dir, "checkout", "-q", "upstream")
	writeFile(t, dir, "a.md", "base\nupstream change\n")
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-q", "-m", "upstream change")
	runIn(t, dir, "checkout", "-q", "main")

	conflict, err := r.Merge("upstream")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !conflict {
		t.Fatalf("Merge() conflict = false, want true")
	}

	if stages, err := r.ConflictStages("a.md"); err != nil || !slices.Equal(stages, []int{1, 3}) {
		t.Fatalf("ConflictStages(a.md) = %v, err=%v, want [1 3]: the local side has no version", stages, err)
	}
	if _, ok, err := r.ShowStage(2, "a.md"); ok || err != nil {
		t.Errorf("ShowStage(2, a.md) ok = %v, err = %v, want false, nil", ok, err)
	}

	if err := r.CheckoutTheirs("a.md"); err != nil {
		t.Fatalf("CheckoutTheirs with no local version: %v", err)
	}
	if err := r.AddPath("a.md"); err != nil {
		t.Fatalf("AddPath: %v", err)
	}
	files, err := r.ConflictedFiles()
	if err != nil {
		t.Fatalf("ConflictedFiles: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("ConflictedFiles after accepting theirs = %v, want none", files)
	}
	if err := r.Commit("merge upstream edit"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if r.hasMergeInProgress() {
		t.Error("merge still in progress after commit, want it completed")
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.md")); err != nil || string(got) != "base\nupstream change\n" {
		t.Errorf("a.md = %q, err=%v, want upstream's content restored", got, err)
	}
}

// TestShowStageAppliesSmudgeFilter guards against regressing to a plain
// `git show :N:<path>`, which reads the raw stored blob and bypasses the
// path's clean/smudge filters. That is a fatal shape for git-crypt users:
// stage blobs come back encrypted, gitloop's conflict backup writes the
// ciphertext to disk, and the next `git add -A` runs the clean filter over
// already-encrypted bytes — producing a double-encrypted file the user can
// never decrypt.
//
// The setup stands in for git-crypt with a ROT13 clean/smudge filter (which
// is bijective, requires no external tooling, and lets us assert plaintext
// equality). ShowStage must return the smudged (working-tree-equivalent)
// bytes for every conflict stage — not the raw ROT13'd blob.
func TestShowStageAppliesSmudgeFilter(t *testing.T) {
	requireGit(t)
	if _, err := exec.LookPath("tr"); err != nil {
		t.Skip("tr not found in PATH")
	}

	dir := t.TempDir()
	r := initRepo(t, dir)

	// The filter must be configured before any file that uses it is
	// added, so git runs the clean filter on the initial blob too.
	runIn(t, dir, "config", "filter.rot13.clean", "tr A-Za-z N-ZA-Mn-za-m")
	runIn(t, dir, "config", "filter.rot13.smudge", "tr A-Za-z N-ZA-Mn-za-m")
	runIn(t, dir, "config", "filter.rot13.required", "true")
	// merge=binary matches what git-crypt sets and forces git to treat
	// the file as binary during a merge — no markers written to the
	// working tree, both sides recorded in the index. That's the exact
	// shape ShowStage must survive.
	writeFile(t, dir, ".gitattributes", "*.secret filter=rot13 merge=binary\n")
	writeFile(t, dir, "s.secret", "base plaintext\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("base"); err != nil {
		t.Fatal(err)
	}
	runIn(t, dir, "branch", "upstream")

	writeFile(t, dir, "s.secret", "ours plaintext\n")
	if err := r.AddAll(); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit("ours"); err != nil {
		t.Fatal(err)
	}

	runIn(t, dir, "checkout", "-q", "upstream")
	writeFile(t, dir, "s.secret", "theirs plaintext\n")
	runIn(t, dir, "add", "-A")
	runIn(t, dir, "commit", "-q", "-m", "theirs")
	runIn(t, dir, "checkout", "-q", "main")

	conflict, err := r.Merge("upstream")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !conflict {
		t.Fatal("Merge() conflict = false, want true for the binary-merge case")
	}

	// Sanity: git left the file marker-less because merge=binary.
	got, err := os.ReadFile(filepath.Join(dir, "s.secret"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "<<<<<<<") {
		t.Fatalf("working tree unexpectedly has conflict markers under merge=binary: %q", got)
	}

	if content, ok, err := r.ShowStage(2, "s.secret"); err != nil || !ok || content != "ours plaintext\n" {
		t.Errorf("ShowStage(2, s.secret) = %q, ok=%v err=%v, want smudged \"ours plaintext\\n\", ok",
			content, ok, err)
	}
	if content, ok, err := r.ShowStage(3, "s.secret"); err != nil || !ok || content != "theirs plaintext\n" {
		t.Errorf("ShowStage(3, s.secret) = %q, ok=%v err=%v, want smudged \"theirs plaintext\\n\", ok",
			content, ok, err)
	}

	if err := r.MergeAbort(); err != nil {
		t.Fatalf("MergeAbort: %v", err)
	}
}

func runIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v (dir=%s): %v\n%s", args, dir, err, out)
	}
}

func runOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v (dir=%s): %v", args, dir, err)
	}
	return string(out)
}
