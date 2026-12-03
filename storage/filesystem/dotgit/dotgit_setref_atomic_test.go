package dotgit

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"
)

const rewrittenRef = plumbing.ReferenceName("refs/heads/main")

func hashRef(digit string) *plumbing.Reference {
	return plumbing.NewHashReference(rewrittenRef, plumbing.NewHash(strings.Repeat(digit, 40)))
}

func newRefDir(t *testing.T) *DotGit {
	t.Helper()
	d := New(osfs.New(t.TempDir()))
	for _, name := range []plumbing.ReferenceName{rewrittenRef, "refs/heads/other"} {
		if err := d.SetRef(plumbing.NewHashReference(name, hashRef("1").Hash()), nil); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// rewrite keeps calling write until the test's reads are done.
func rewrite(t *testing.T, write func(i int) error, read func(i int)) {
	t.Helper()
	var done atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !done.Load(); i++ {
			if err := write(i); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
	}()
	defer wg.Wait()
	defer done.Store(true)
	for i := range 5000 {
		read(i)
	}
}

func TestSetRefNeverHidesTheRefFromConcurrentReaders(t *testing.T) {
	t.Parallel()
	for name, guarded := range map[string]bool{"unconditional": false, "compare-and-swap": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newRefDir(t)
			current := hashRef("1")
			rewrite(t, func(i int) error {
				next := hashRef([]string{"2", "1"}[i%2])
				var old *plumbing.Reference
				if guarded {
					old = current
				}
				current = next
				return d.SetRef(next, old)
			}, func(i int) {
				got, err := d.Ref(rewrittenRef)
				if err != nil {
					t.Fatalf("read %d: %v", i, err)
				}
				if h := got.Hash(); h != hashRef("1").Hash() && h != hashRef("2").Hash() {
					t.Fatalf("read %d: torn value %s", i, h)
				}
				refs, err := d.Refs()
				if err != nil {
					t.Fatalf("listing %d: %v", i, err)
				}
				if !slices.ContainsFunc(refs, func(r *plumbing.Reference) bool { return r.Name() == rewrittenRef }) {
					t.Fatalf("listing %d omitted %s", i, rewrittenRef)
				}
			})
		})
	}
}

func TestSetRefShorterSymbolicTargetReplacesTheLongerOne(t *testing.T) {
	t.Parallel()
	d := New(osfs.New(t.TempDir()))
	long := plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/a-much-longer-branch-name")
	short := plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/b")
	for _, ref := range []*plumbing.Reference{long, short} {
		if err := d.SetRef(ref, nil); err != nil {
			t.Fatal(err)
		}
		got, err := d.Ref(plumbing.HEAD)
		if err != nil || got.Target() != ref.Target() {
			t.Fatalf("HEAD = %v, %v; want %s", got, err, ref.Target())
		}
	}
	// What a reader sees between the shorter write and the truncate.
	tail := fmt.Sprintf("ref: %s\nmuch-longer-branch-name\n", short.Target())
	if err := util.WriteFile(d.fs, "HEAD", []byte(tail), 0o666); err != nil {
		t.Fatal(err)
	}
	got, err := d.Ref(plumbing.HEAD)
	if err != nil || got.Target() != short.Target() {
		t.Fatalf("HEAD with a stale tail = %v, %v; want %s", got, err, short.Target())
	}
}

func TestSetRefStaleCompareLeavesTheRefAlone(t *testing.T) {
	t.Parallel()
	d := newRefDir(t)
	if err := d.SetRef(hashRef("3"), hashRef("2")); !errors.Is(err, storage.ErrReferenceHasChanged) {
		t.Fatalf("stale compare = %v, want ErrReferenceHasChanged", err)
	}
	got, err := d.Ref(rewrittenRef)
	if err != nil || got.Hash() != hashRef("1").Hash() {
		t.Fatalf("ref after refused write = %v, %v", got, err)
	}
}
