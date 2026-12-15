package git

import (
	"os"
	"path/filepath"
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
