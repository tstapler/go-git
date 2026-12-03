package dotgit

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"
)

const atomicRefName = plumbing.ReferenceName("refs/heads/main")

func hashRef(digit string) *plumbing.Reference {
	return plumbing.NewHashReference(atomicRefName, plumbing.NewHash(strings.Repeat(digit, 40)))
}

func newRefDir(t *testing.T) *DotGit {
	t.Helper()
	d := New(osfs.New(t.TempDir()))
	if err := d.SetRef(hashRef("1"), nil); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSetRefNeverExposesAMissingRefToReaders(t *testing.T) {
	t.Parallel()
	for name, guarded := range map[string]bool{"unconditional": false, "compare-and-swap": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newRefDir(t)
			var done atomic.Bool
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer done.Store(true)
				current := hashRef("1")
				for i := 0; i < 2000; i++ {
					next := hashRef([]string{"2", "1"}[i%2])
					var old *plumbing.Reference
					if guarded {
						old = current
					}
					if err := d.SetRef(next, old); err != nil {
						t.Errorf("SetRef: %v", err)
						return
					}
					current = next
				}
			}()
			for !done.Load() {
				if _, err := d.Ref(atomicRefName); err != nil {
					t.Errorf("reader saw: %v", err)
					break
				}
				if _, err := d.Refs(); err != nil {
					t.Errorf("listing saw: %v", err)
					break
				}
			}
			wg.Wait()
		})
	}
}

func TestSetRefRefusesWhileLockedAndLeavesTheRefAlone(t *testing.T) {
	t.Parallel()
	d := newRefDir(t)
	if err := util.WriteFile(d.fs, atomicRefName.String()+".lock", nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := d.SetRef(hashRef("2"), nil); !errors.Is(err, ErrReferenceLocked) {
		t.Fatalf("SetRef while locked = %v, want ErrReferenceLocked", err)
	}
	got, err := d.Ref(atomicRefName)
	if err != nil || got.Hash() != hashRef("1").Hash() {
		t.Fatalf("ref after refused write = %v, %v", got, err)
	}
	// A lock left behind by a crash must not break listing.
	refs, err := d.Refs()
	if err != nil {
		t.Fatalf("Refs with a leftover lock: %v", err)
	}
	for _, r := range refs {
		if strings.HasSuffix(r.Name().String(), ".lock") {
			t.Fatalf("lock file listed as a ref: %s", r.Name())
		}
	}
}

func TestSetRefFailedCompareLeavesNoLockOrEmptyFile(t *testing.T) {
	t.Parallel()
	d := newRefDir(t)
	if err := d.SetRef(hashRef("3"), hashRef("2")); !errors.Is(err, storage.ErrReferenceHasChanged) {
		t.Fatalf("stale compare = %v, want ErrReferenceHasChanged", err)
	}
	missing := plumbing.ReferenceName("refs/heads/absent")
	old := plumbing.NewHashReference(missing, hashRef("1").Hash())
	if err := d.SetRef(plumbing.NewHashReference(missing, hashRef("2").Hash()), old); err == nil {
		t.Fatal("compare against a missing ref succeeded")
	}
	for _, path := range []string{atomicRefName.String() + ".lock", missing.String(), missing.String() + ".lock"} {
		if _, err := d.fs.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s left behind (stat err %v)", path, err)
		}
	}
}

func TestSetRefConcurrentCompareAndSwapHasOneWinner(t *testing.T) {
	t.Parallel()
	d := newRefDir(t)
	current := hashRef("1")
	for round := 0; round < 50; round++ {
		next := []string{"2", "3", "4", "5", "6", "7", "8", "9"}
		var wins atomic.Int32
		var winner atomic.Value
		var wg sync.WaitGroup
		for _, digit := range next {
			if hashRef(digit).Hash() == current.Hash() {
				continue
			}
			wg.Add(1)
			go func(ref *plumbing.Reference) {
				defer wg.Done()
				err := d.SetRef(ref, current)
				if err == nil {
					wins.Add(1)
					winner.Store(ref)
				} else if !errors.Is(err, storage.ErrReferenceHasChanged) && !errors.Is(err, ErrReferenceLocked) {
					t.Errorf("SetRef: %v", err)
				}
			}(hashRef(digit))
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("round %d: %d writers won, want 1", round, wins.Load())
		}
		current = winner.Load().(*plumbing.Reference)
	}
}
