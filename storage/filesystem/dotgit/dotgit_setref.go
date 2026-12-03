package dotgit

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage"

	"github.com/go-git/go-billy/v5"
)

func (d *DotGit) setRef(fileName, content string, old *plumbing.Reference) (err error) {
	if billy.CapabilityCheck(d.fs, billy.ReadAndWriteCapability) {
		return d.setRefRwfs(fileName, content, old)
	}

	return d.setRefNorwfs(fileName, content, old)
}

// ErrReferenceLocked is returned when a reference's lock file stays taken for
// refLockTimeout. As with git, a lock left behind by a crashed writer has to be removed by hand.
var ErrReferenceLocked = errors.New("reference is locked")

const (
	refLockSuffix  = ".lock"
	refLockTimeout = time.Second
	refLockMaxWait = 20 * time.Millisecond
)

// setRefRwfs follows git's protocol: write "<ref>.lock", created exclusively, then rename it
// over the ref, so a concurrent reader sees the old value or the new one, never an empty file.
func (d *DotGit) setRefRwfs(fileName, content string, old *plumbing.Reference) (err error) {
	lockName := fileName + refLockSuffix
	lock, err := d.createRefLock(lockName)
	if err != nil {
		return err
	}

	committed := false
	defer func() {
		if !committed {
			_ = d.fs.Remove(lockName)
		}
	}()

	err = d.checkReference(fileName, old)
	if err == nil {
		_, err = lock.Write([]byte(content))
	}
	if closeErr := lock.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	if err := d.fs.Rename(lockName, fileName); err != nil {
		return err
	}
	committed = true
	return nil
}

func (d *DotGit) createRefLock(lockName string) (billy.File, error) {
	deadline := time.Now().Add(refLockTimeout)
	for wait := time.Millisecond; ; wait = min(2*wait, refLockMaxWait) {
		f, err := d.fs.OpenFile(lockName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: %s exists", ErrReferenceLocked, lockName)
		}
		time.Sleep(wait)
	}
}

// checkReference fails unless the stored reference, loose or packed, still matches old.
// The caller holds the reference's lock.
func (d *DotGit) checkReference(fileName string, old *plumbing.Reference) error {
	if old == nil {
		return nil
	}

	ref, err := d.readReferenceFile(".", fileName)
	if os.IsNotExist(err) || errors.Is(err, ErrEmptyRefFile) {
		ref, err = d.packedRef(old.Name())
	}
	if err != nil {
		return err
	}
	if ref.Hash() != old.Hash() {
		return storage.ErrReferenceHasChanged
	}
	return nil
}

// There are some filesystems that don't support opening files in RDWD mode.
// In these filesystems the standard SetRef function can not be used as it
// reads the reference file to check that it's not modified before updating it.
//
// This version of the function writes the reference without extra checks
// making it compatible with these simple filesystems. This is usually not
// a problem as they should be accessed by only one process at a time.
func (d *DotGit) setRefNorwfs(fileName, content string, old *plumbing.Reference) error {
	_, err := d.fs.Stat(fileName)
	if err == nil && old != nil {
		fRead, err := d.fs.Open(fileName)
		if err != nil {
			return err
		}

		ref, err := d.readReferenceFrom(fRead, old.Name().String())
		fRead.Close()

		if err != nil {
			return err
		}

		if ref.Hash() != old.Hash() {
			return fmt.Errorf("reference has changed concurrently")
		}
	}

	f, err := d.fs.Create(fileName)
	if err != nil {
		return err
	}

	defer f.Close()

	_, err = f.Write([]byte(content))
	return err
}
