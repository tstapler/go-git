package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/stretchr/testify/require"
)

func TestPlainOpen_NegativeFetchRefSpecs(t *testing.T) {
	dir := t.TempDir()
	_, err := PlainInit(dir, false)
	require.NoError(t, err)

	cfgPath := filepath.Join(dir, ".git", "config")
	f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString("[remote \"origin\"]\n\turl = https://example.com/x.git\n" +
		"\tfetch = +refs/heads/*:refs/remotes/origin/*\n" +
		"\tfetch = ^refs/heads/pull.request.*\n\tfetch = ^refs/heads/@*\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	r, err := PlainOpen(dir)
	require.NoError(t, err)
	remote, err := r.Remote("origin")
	require.NoError(t, err)
	require.Len(t, remote.Config().Fetch, 3)
}

func TestExcludeNegativeRefs(t *testing.T) {
	refs := make(memory.ReferenceStorage)
	for _, n := range []string{"refs/heads/main", "refs/heads/pull.request.7", "refs/heads/@me"} {
		require.NoError(t, refs.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(n), plumbing.NewHash("1111111111111111111111111111111111111111"))))
	}
	pos, neg := splitNegativeRefSpecs([]config.RefSpec{"+refs/heads/*:refs/remotes/o/*", "^refs/heads/pull.request.*", "^refs/heads/@*"})
	require.Len(t, pos, 1)
	kept := excludeNegativeRefs(refs, neg)
	require.Len(t, kept, 1)
	_, err := kept.Reference("refs/heads/main")
	require.NoError(t, err)
}

func gitCLI(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	require.NoError(t, err, string(out))
}

func refNames(t *testing.T, r *Repository, prefix string) []string {
	t.Helper()
	it, err := r.References()
	require.NoError(t, err)
	var out []string
	require.NoError(t, it.ForEach(func(ref *plumbing.Reference) error {
		if strings.HasPrefix(ref.Name().String(), prefix) {
			out = append(out, ref.Name().String())
		}
		return nil
	}))
	sort.Strings(out)
	return out
}

func newNegativeUpstream(t *testing.T) string {
	t.Helper()
	up := t.TempDir()
	gitCLI(t, up, "init", "-q", "-b", "main")
	gitCLI(t, up, "commit", "-q", "--allow-empty", "-m", "a")
	for _, b := range []string{"feat", "pull.request.1", "@me"} {
		gitCLI(t, up, "branch", b)
	}
	gitCLI(t, up, "commit", "-q", "--allow-empty", "-m", "b")
	gitCLI(t, up, "tag", "rc9")
	gitCLI(t, up, "tag", "v9")
	return up
}

func newNegativeRemote(t *testing.T, url string, fetch ...string) (*Repository, *Remote) {
	t.Helper()
	r, err := PlainInit(t.TempDir(), false)
	require.NoError(t, err)
	specs := make([]config.RefSpec, len(fetch))
	for i, f := range fetch {
		specs[i] = config.RefSpec(f)
	}
	rem, err := r.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url}, Fetch: specs})
	require.NoError(t, err)
	return r, rem
}

const posSpec = "+refs/heads/*:refs/remotes/origin/*"

// Real git fetch skips ^refs/heads/pull.request.* and ^refs/heads/@* (verified with git 2.50).
func TestFetch_NegativeRefSpecsExcludeMatchingBranches(t *testing.T) {
	up := newNegativeUpstream(t)
	r, rem := newNegativeRemote(t, up, posSpec, "^refs/heads/pull.request.*", "^refs/heads/@*")
	require.NoError(t, rem.Fetch(&FetchOptions{}))
	require.Equal(t, []string{"refs/remotes/origin/feat", "refs/remotes/origin/main"}, refNames(t, r, "refs/remotes"))
}

// git keeps a tracking ref whose remote branch still exists but is excluded;
// it prunes only branches that are really gone.
func TestFetch_PruneKeepsExcludedTrackingRefAndPrunesGoneOne(t *testing.T) {
	up := newNegativeUpstream(t)
	// Unforced spec: RefSpec.Reverse keeps the "+" on the dst side, so pruneRemotes
	// (pre-existing) treats every local ref as gone for "+" specs.
	r, rem := newNegativeRemote(t, up, "refs/heads/*:refs/remotes/origin/*", "^refs/heads/pull.request.*")
	h := plumbing.NewHash("0000000000000000000000000000000000000001")
	require.NoError(t, r.Storer.SetReference(plumbing.NewHashReference("refs/remotes/origin/pull.request.1", h)))
	require.NoError(t, r.Storer.SetReference(plumbing.NewHashReference("refs/remotes/origin/gone", h)))
	require.NoError(t, rem.Fetch(&FetchOptions{Prune: true}))
	names := refNames(t, r, "refs/remotes")
	require.Contains(t, names, "refs/remotes/origin/pull.request.1")
	require.NotContains(t, names, "refs/remotes/origin/gone")
}

func TestFetch_NegativeRefSpecExcludesTagsWithAllTags(t *testing.T) {
	up := newNegativeUpstream(t)
	r, rem := newNegativeRemote(t, up, posSpec, "^refs/tags/rc*")
	require.NoError(t, rem.Fetch(&FetchOptions{Tags: AllTags}))
	require.Equal(t, []string{"refs/tags/v9"}, refNames(t, r, "refs/tags"))
}

// Config negatives are not applied to explicit command-line refspecs (same as git).
func TestFetch_ExplicitRefSpecIgnoresConfigNegatives(t *testing.T) {
	up := newNegativeUpstream(t)
	r, rem := newNegativeRemote(t, up, posSpec, "^refs/heads/pull.request.*")
	require.NoError(t, rem.Fetch(&FetchOptions{RefSpecs: []config.RefSpec{"refs/heads/pull.request.1:refs/remotes/o/pr1"}}))
	require.Equal(t, []string{"refs/remotes/o/pr1"}, refNames(t, r, "refs/remotes"))
}

func TestPush_NegativeRefSpecExcludesMatchingBranches(t *testing.T) {
	src := newNegativeUpstream(t)
	dst := t.TempDir()
	gitCLI(t, dst, "init", "-q", "--bare")
	r, err := PlainOpen(src)
	require.NoError(t, err)
	rem, err := r.CreateRemote(&config.RemoteConfig{Name: "dst", URLs: []string{dst}})
	require.NoError(t, err)
	require.NoError(t, rem.Push(&PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{
		"refs/heads/*:refs/heads/*", "^refs/heads/pull.request.*", "^refs/heads/@*"}}))
	d, err := PlainOpen(dst)
	require.NoError(t, err)
	require.Equal(t, []string{"refs/heads/feat", "refs/heads/main"}, refNames(t, d, "refs/heads"))
}

func TestPush_OnlyNegativeRefSpecPushesNothing(t *testing.T) {
	src := newNegativeUpstream(t)
	dst := t.TempDir()
	gitCLI(t, dst, "init", "-q", "--bare")
	r, err := PlainOpen(src)
	require.NoError(t, err)
	rem, err := r.CreateRemote(&config.RemoteConfig{Name: "dst", URLs: []string{dst}})
	require.NoError(t, err)
	err = rem.Push(&PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{"^refs/heads/feat"}})
	require.ErrorIs(t, err, NoErrAlreadyUpToDate)
	d, err := PlainOpen(dst)
	require.NoError(t, err)
	require.Empty(t, refNames(t, d, "refs/"))
}

func pushTarget(t *testing.T) (src string, dst string, rem *Remote) {
	t.Helper()
	src = newNegativeUpstream(t)
	dst = t.TempDir()
	gitCLI(t, dst, "init", "-q", "--bare")
	r, err := PlainOpen(src)
	require.NoError(t, err)
	rem, err = r.CreateRemote(&config.RemoteConfig{Name: "dst", URLs: []string{dst}})
	require.NoError(t, err)
	return src, dst, rem
}

// A remote ref excluded by a negative spec must survive --prune (git keeps it).
func TestPush_PruneKeepsRemoteRefExcludedByNegative(t *testing.T) {
	_, dst, rem := pushTarget(t)
	require.NoError(t, rem.Push(&PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{"refs/heads/*:refs/heads/*"}}))
	err := rem.Push(&PushOptions{RemoteName: "dst", Prune: true, RefSpecs: []config.RefSpec{
		"refs/heads/*:refs/heads/*", "^refs/heads/feat"}})
	if err != nil {
		require.ErrorIs(t, err, NoErrAlreadyUpToDate)
	}
	d, err := PlainOpen(dst)
	require.NoError(t, err)
	require.Contains(t, refNames(t, d, "refs/heads"), "refs/heads/feat")
}

// git matches push negatives against the destination name.
func TestPush_NegativeMatchesDestinationName(t *testing.T) {
	_, dst, rem := pushTarget(t)
	require.NoError(t, rem.Push(&PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{
		"refs/heads/feat:refs/heads/f3", "+refs/heads/main:refs/heads/f2", "^refs/heads/f3", "^refs/heads/main"}}))
	d, err := PlainOpen(dst)
	require.NoError(t, err)
	require.Equal(t, []string{"refs/heads/f2"}, refNames(t, d, "refs/heads"))
}

// Push must not rewrite the caller's options: a reused value keeps its negatives.
func TestPush_DoesNotMutateCallerRefSpecs(t *testing.T) {
	_, _, rem := pushTarget(t)
	opts := &PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{"^refs/heads/feat"}}
	require.ErrorIs(t, rem.Push(opts), NoErrAlreadyUpToDate)
	require.Equal(t, []config.RefSpec{"^refs/heads/feat"}, opts.RefSpecs)
}

// An excluded ref must not trip the fast-forward check (git never considers it).
func TestPush_ExcludedDivergedRefDoesNotFail(t *testing.T) {
	src, dst, rem := pushTarget(t)
	require.NoError(t, rem.Push(&PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{"refs/heads/*:refs/heads/*"}}))
	gitCLI(t, src, "checkout", "-q", "feat")
	gitCLI(t, src, "commit", "-q", "--allow-empty", "-m", "local-only")
	gitCLI(t, src, "checkout", "-q", "-b", "other", "main")
	gitCLI(t, src, "commit", "-q", "--allow-empty", "-m", "remote-only")
	gitCLI(t, src, "push", "-q", "--force", dst, "other:refs/heads/feat")
	gitCLI(t, src, "checkout", "-q", "main")
	gitCLI(t, src, "branch", "-q", "-D", "other")
	r, err := PlainOpen(src)
	require.NoError(t, err)
	rem2, err := r.Remote("dst")
	require.NoError(t, err)
	err = rem2.Push(&PushOptions{RemoteName: "dst", RefSpecs: []config.RefSpec{
		"refs/heads/*:refs/heads/*", "^refs/heads/feat"}})
	if err != nil {
		require.ErrorIs(t, err, NoErrAlreadyUpToDate)
	}
}
