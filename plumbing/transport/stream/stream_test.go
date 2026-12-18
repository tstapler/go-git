package stream_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/plumbing/transport/stream"
	"github.com/stretchr/testify/require"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := c.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Fatalf("git %v: %v\n%s", args, err, ee.Stderr)
	}
	require.NoError(t, err)
	return string(out)
}

func fsck(t *testing.T, dir string) {
	t.Helper()
	run(t, dir, "fsck", "--full", "--strict")
}

func refs(t *testing.T, dir string) string {
	t.Helper()
	return run(t, dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags")
}

// peer is a server side hosting repositories under root, reachable only
// through in-memory streams.
type peer struct {
	t    *testing.T
	root string
	// wrap lets a test tamper with the server end of every stream.
	wrap func(service string, rwc io.ReadWriteCloser) io.ReadWriteCloser

	mu       sync.Mutex
	services []string
	paths    []string
	served   atomic.Int64 // bytes the server wrote
	done     sync.WaitGroup
	errs     chan error
}

func newPeer(t *testing.T) *peer {
	t.Helper()
	p := &peer{t: t, root: t.TempDir(), errs: make(chan error, 64)}
	t.Cleanup(func() {
		p.done.Wait()
	})
	return p
}

type countingConn struct {
	io.ReadWriteCloser
	n *atomic.Int64
}

func (c countingConn) Write(b []byte) (int, error) {
	c.n.Add(int64(len(b)))
	return c.ReadWriteCloser.Write(b)
}

func (p *peer) dial(service string, ep *transport.Endpoint, _ transport.AuthMethod) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	p.services = append(p.services, service)
	p.paths = append(p.paths, ep.Path)
	p.mu.Unlock()

	c, s := newConnPair(service)
	var srv io.ReadWriteCloser = countingConn{s, &p.served}
	if p.wrap != nil {
		srv = p.wrap(service, srv)
	}
	p.done.Add(1)
	go func() {
		defer p.done.Done()
		err := stream.Serve(context.Background(), srv, service, ep,
			server.NewServer(server.NewFilesystemLoader(osfs.New(p.root))))
		if err != nil {
			p.t.Logf("serve %s: %v", service, err)
		}
		p.errs <- err
	}()
	return c, nil
}

// newConnPair returns a net.Pipe for fetches (no half-close available, none
// needed) and a half-closable duplex for pushes.
func newConnPair(service string) (io.ReadWriteCloser, io.ReadWriteCloser) {
	if service == transport.UploadPackServiceName {
		return net.Pipe()
	}
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	return &duplex{cr, cw}, &duplex{sr, sw}
}

type duplex struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (d *duplex) Read(b []byte) (int, error)  { return d.r.Read(b) }
func (d *duplex) Write(b []byte) (int, error) { return d.w.Write(b) }
func (d *duplex) CloseWrite() error           { return d.w.Close() }
func (d *duplex) Close() error                { d.r.Close(); return d.w.Close() }

var schemeSeq atomic.Int64

// install registers the peer under a fresh URL scheme and returns a URL for repo.
func (p *peer) install(t *testing.T, repo string) string {
	t.Helper()
	scheme := "ssqtest" + string(rune('a'+schemeSeq.Add(1)%26)) + strings.ReplaceAll(t.Name(), "/", "")
	scheme = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return -1
	}, scheme)
	client.InstallProtocol(scheme, stream.NewClient(p.dial))
	t.Cleanup(func() { client.InstallProtocol(scheme, nil) })
	return scheme + "://peer/" + repo
}

// serveErrs waits for every stream served so far and returns their joined errors.
func (p *peer) serveErrs() error {
	p.done.Wait()
	var errs []error
	for {
		select {
		case err := <-p.errs:
			errs = append(errs, err)
		default:
			return errors.Join(errs...)
		}
	}
}

func (p *peer) lastServeErr(t *testing.T) error {
	t.Helper()
	select {
	case err := <-p.errs:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("server never finished")
		return nil
	}
}

// seed creates a bare repo "<root>/<name>" holding a main branch, a feat
// branch and a tag, built with the git CLI.
func (p *peer) seed(t *testing.T, name string, bigBlob bool) string {
	t.Helper()
	work := t.TempDir()
	run(t, work, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o644))
	if bigBlob {
		blob := make([]byte, 300*1024)
		_, err := rand.Read(blob)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(work, "big.bin"), blob, 0o644))
	}
	run(t, work, "add", ".")
	run(t, work, "commit", "-q", "-m", "one")
	run(t, work, "branch", "feat")
	run(t, work, "tag", "v1")
	require.NoError(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("two\n"), 0o644))
	run(t, work, "commit", "-q", "-am", "two")
	bare := filepath.Join(p.root, name)
	run(t, p.root, "clone", "-q", "--bare", work, name)
	return bare
}

func TestClone_OverStream_MatchesGitCLI(t *testing.T) {
	p := newPeer(t)
	bare := p.seed(t, "r.git", false)
	url := p.install(t, "r.git")

	dst := t.TempDir()
	_, err := git.PlainClone(dst, true, &git.CloneOptions{URL: url})
	require.NoError(t, err)

	fsck(t, dst)
	tracked := run(t, dst, "for-each-ref", "--format=%(refname) %(objectname)", "refs/remotes/origin", "refs/tags")
	tracked = strings.ReplaceAll(tracked, "refs/remotes/origin/", "refs/heads/")
	want := run(t, bare, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags")
	require.Equal(t, want, tracked)
	require.Equal(t, []string{"git-upload-pack"}, p.services)
	require.Equal(t, []string{"/r.git"}, p.paths)
	require.NoError(t, p.lastServeErr(t))
}

func TestFetch_Incremental_SendsHavesAndStaysSmall(t *testing.T) {
	p := newPeer(t)
	bare := p.seed(t, "r.git", true)
	url := p.install(t, "r.git")

	dst := t.TempDir()
	r, err := git.PlainClone(dst, true, &git.CloneOptions{URL: url})
	require.NoError(t, err)
	cloneBytes := p.served.Load()
	require.Greater(t, cloneBytes, int64(300*1024))
	require.NoError(t, p.lastServeErr(t))

	// Up to date: the client sends only a flush; server must end cleanly.
	err = r.Fetch(&git.FetchOptions{})
	require.ErrorIs(t, err, git.NoErrAlreadyUpToDate)
	require.NoError(t, p.lastServeErr(t), "a client that has nothing to fetch is not a server error")

	work := t.TempDir()
	run(t, work, "clone", "-q", bare, ".")
	require.NoError(t, os.WriteFile(filepath.Join(work, "b.txt"), []byte("new\n"), 0o644))
	run(t, work, "add", ".")
	run(t, work, "commit", "-q", "-m", "three")
	run(t, work, "push", "-q", "origin", "main")

	before := p.served.Load()
	require.NoError(t, r.Fetch(&git.FetchOptions{RefSpecs: []config.RefSpec{"+refs/heads/*:refs/heads/*"}}))
	incr := p.served.Load() - before
	require.Less(t, incr, int64(20*1024), "haves must keep the 300 KiB blob out of the pack (sent %d)", incr)

	require.NoError(t, p.lastServeErr(t))
	fsck(t, dst)
	require.Equal(t, refs(t, bare), refs(t, dst))
}

// A client commit the server never saw must not break negotiation.
func TestFetch_ClientHasUnknownLocalCommit(t *testing.T) {
	p := newPeer(t)
	bare := p.seed(t, "r.git", false)
	url := p.install(t, "r.git")

	dst := t.TempDir()
	r, err := git.PlainClone(dst, false, &git.CloneOptions{URL: url})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dst, "local.txt"), []byte("x\n"), 0o644))
	run(t, dst, "add", ".")
	run(t, dst, "commit", "-q", "-m", "local only")

	work := t.TempDir()
	run(t, work, "clone", "-q", bare, ".")
	run(t, work, "commit", "-q", "--allow-empty", "-m", "remote news")
	run(t, work, "push", "-q", "origin", "main")

	require.NoError(t, r.Fetch(&git.FetchOptions{}))
	fsck(t, dst)
	require.Equal(t, strings.TrimSpace(run(t, bare, "rev-parse", "main")),
		strings.TrimSpace(run(t, dst, "rev-parse", "refs/remotes/origin/main")))
}

func newClientRepo(t *testing.T) (*git.Repository, string) {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("1\n"), 0o644))
	run(t, dir, "add", ".")
	run(t, dir, "commit", "-q", "-m", "c1")
	r, err := git.PlainOpen(dir)
	require.NoError(t, err)
	return r, dir
}

func newBare(t *testing.T, p *peer, name string) string {
	t.Helper()
	bare := filepath.Join(p.root, name)
	run(t, p.root, "init", "-q", "--bare", name)
	return bare
}

func TestPush_CreateUpdateDelete_MatchesGitCLI(t *testing.T) {
	p := newPeer(t)
	bare := newBare(t, p, "dst.git")
	url := p.install(t, "dst.git")
	r, dir := newClientRepo(t)
	_, err := r.CreateRemote(&config.RemoteConfig{Name: "ssq", URLs: []string{url}})
	require.NoError(t, err)

	// create
	run(t, dir, "branch", "topic")
	run(t, dir, "tag", "t1")
	require.NoError(t, r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: []config.RefSpec{
		"refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*"}}))
	require.Equal(t, refs(t, dir), refs(t, bare))
	fsck(t, bare)

	// nothing new: the client sends only a flush and the server must not call that an error
	err = r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: []config.RefSpec{
		"refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*"}})
	require.ErrorIs(t, err, git.NoErrAlreadyUpToDate)

	// update (fast-forward)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("2\n"), 0o644))
	run(t, dir, "commit", "-q", "-am", "c2")
	require.NoError(t, r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: []config.RefSpec{"refs/heads/main:refs/heads/main"}}))
	require.Equal(t, strings.TrimSpace(run(t, dir, "rev-parse", "main")), strings.TrimSpace(run(t, bare, "rev-parse", "main")))
	fsck(t, bare)

	// delete
	require.NoError(t, r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: []config.RefSpec{":refs/heads/topic"}}))
	require.NotContains(t, refs(t, bare), "refs/heads/topic")
	require.Contains(t, refs(t, bare), "refs/heads/main")
	fsck(t, bare)

	require.NoError(t, p.serveErrs())

	// the oracle can read what we pushed
	chk := t.TempDir()
	run(t, chk, "clone", "-q", "-b", "main", bare, ".")
	run(t, chk, "log", "--oneline")
}

func TestPush_RejectedNonFastForward_ReportsError(t *testing.T) {
	p := newPeer(t)
	newBare(t, p, "dst.git")
	url := p.install(t, "dst.git")
	r, dir := newClientRepo(t)
	_, err := r.CreateRemote(&config.RemoteConfig{Name: "ssq", URLs: []string{url}})
	require.NoError(t, err)
	spec := []config.RefSpec{"refs/heads/main:refs/heads/main"}
	require.NoError(t, r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: spec}))

	run(t, dir, "reset", "-q", "--hard", "HEAD")
	run(t, dir, "commit", "-q", "--amend", "-m", "rewritten")
	err = r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: spec})
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-fast-forward")

	require.NoError(t, r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: []config.RefSpec{"+refs/heads/main:refs/heads/main"}}))
}

// Negative refspecs (ssq.11) must apply identically over the stream transport.
func TestNegativeRefSpecs_OverStream(t *testing.T) {
	p := newPeer(t)
	bare := p.seed(t, "r.git", false)
	run(t, bare, "branch", "pull.request.1", "main")
	url := p.install(t, "r.git")

	dst := t.TempDir()
	r, err := git.PlainInit(dst, false)
	require.NoError(t, err)
	_, err = r.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url},
		Fetch: []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*", "^refs/heads/pull.request.*"}})
	require.NoError(t, err)
	require.NoError(t, r.Fetch(&git.FetchOptions{}))
	out := run(t, dst, "for-each-ref", "--format=%(refname)", "refs/remotes")
	require.Contains(t, out, "refs/remotes/origin/main")
	require.Contains(t, out, "refs/remotes/origin/feat")
	require.NotContains(t, out, "pull.request")

	// push side
	bare2 := newBare(t, p, "dst.git")
	url2 := p.install(t, "dst.git")
	_, err = r.CreateRemote(&config.RemoteConfig{Name: "ssq", URLs: []string{url2}})
	require.NoError(t, err)
	run(t, dst, "branch", "keep", "refs/remotes/origin/main")
	run(t, dst, "branch", "skip", "refs/remotes/origin/main")
	require.NoError(t, r.Push(&git.PushOptions{RemoteName: "ssq", RefSpecs: []config.RefSpec{
		"refs/heads/*:refs/heads/*", "^refs/heads/skip"}}))
	got := run(t, bare2, "for-each-ref", "--format=%(refname)")
	require.Contains(t, got, "refs/heads/keep")
	require.NotContains(t, got, "refs/heads/skip")
}

func TestPush_StreamWithoutHalfClose_FailsFast(t *testing.T) {
	client.InstallProtocol("ssqnohc", stream.NewClient(func(string, *transport.Endpoint, transport.AuthMethod) (io.ReadWriteCloser, error) {
		c, s := net.Pipe()
		t.Cleanup(func() { s.Close() })
		return c, nil
	}))
	t.Cleanup(func() { client.InstallProtocol("ssqnohc", nil) })
	r, _ := newClientRepo(t)
	_, err := r.CreateRemote(&config.RemoteConfig{Name: "x", URLs: []string{"ssqnohc://peer/x.git"}})
	require.NoError(t, err)
	err = r.Push(&git.PushOptions{RemoteName: "x"})
	require.ErrorIs(t, err, stream.ErrNoHalfClose)
}

func TestClone_RepositoryNotFound(t *testing.T) {
	p := newPeer(t)
	url := p.install(t, "missing.git")
	_, err := git.PlainClone(t.TempDir(), true, &git.CloneOptions{URL: url})
	require.ErrorIs(t, err, transport.ErrRepositoryNotFound)
	require.ErrorIs(t, p.lastServeErr(t), transport.ErrRepositoryNotFound)
}

func TestDialError_IsReturned(t *testing.T) {
	boom := errors.New("tunnel down")
	client.InstallProtocol("ssqdialerr", stream.NewClient(func(string, *transport.Endpoint, transport.AuthMethod) (io.ReadWriteCloser, error) {
		return nil, boom
	}))
	t.Cleanup(func() { client.InstallProtocol("ssqdialerr", nil) })
	_, err := git.PlainClone(t.TempDir(), true, &git.CloneOptions{URL: "ssqdialerr://peer/x.git"})
	require.ErrorIs(t, err, boom)
}

// truncAfter forwards the first n bytes written, then closes the stream
// ("peer closes mid-pack").
type truncAfter struct {
	io.ReadWriteCloser
	left int
}

func (c *truncAfter) Write(b []byte) (int, error) {
	if c.left <= 0 {
		_ = c.Close()
		return 0, io.ErrClosedPipe
	}
	if len(b) > c.left {
		n, _ := c.ReadWriteCloser.Write(b[:c.left])
		c.left = 0
		_ = c.Close()
		return n, io.ErrClosedPipe
	}
	c.left -= len(b)
	return c.ReadWriteCloser.Write(b)
}

func TestClone_PeerClosesMidPack_Errors(t *testing.T) {
	p := newPeer(t)
	p.seed(t, "r.git", true)
	// Advertisement is a few hundred bytes; cut well inside the 300 KiB pack.
	p.wrap = func(_ string, rwc io.ReadWriteCloser) io.ReadWriteCloser {
		return &truncAfter{rwc, 4096}
	}
	url := p.install(t, "r.git")
	dst := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := git.PlainClone(dst, true, &git.CloneOptions{URL: url})
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("clone hung after peer closed mid-pack")
	}
}

func TestClone_MalformedAdvertisement_Errors(t *testing.T) {
	client.InstallProtocol("ssqbad", stream.NewClient(func(string, *transport.Endpoint, transport.AuthMethod) (io.ReadWriteCloser, error) {
		c, s := net.Pipe()
		go io.Copy(io.Discard, s) //nolint:errcheck // a real peer keeps reading
		go func() {
			_, _ = s.Write([]byte("zzzz this is not pkt-line"))
			_ = s.Close()
		}()
		return c, nil
	}))
	t.Cleanup(func() { client.InstallProtocol("ssqbad", nil) })
	done := make(chan error, 1)
	go func() {
		_, err := git.PlainClone(t.TempDir(), true, &git.CloneOptions{URL: "ssqbad://peer/x.git"})
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("clone hung on malformed advertisement")
	}
}

func TestClone_PeerClosesBeforeAdvertisement_UnexpectedEOF(t *testing.T) {
	client.InstallProtocol("ssqeof", stream.NewClient(func(string, *transport.Endpoint, transport.AuthMethod) (io.ReadWriteCloser, error) {
		c, s := net.Pipe()
		_ = s.Close()
		return c, nil
	}))
	t.Cleanup(func() { client.InstallProtocol("ssqeof", nil) })
	_, err := git.PlainClone(t.TempDir(), true, &git.CloneOptions{URL: "ssqeof://peer/x.git"})
	require.Error(t, err)
}

func TestServe_UnknownService(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	got := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(c)
		got <- string(b)
	}()
	ep, err := transport.NewEndpoint("ssq://peer/x.git")
	require.NoError(t, err)
	err = stream.Serve(context.Background(), s, "git-upload-archive", ep, server.NewServer(server.MapLoader{}))
	require.Error(t, err)
	require.Contains(t, <-got, "ERR unsupported service")
}

func TestServe_ContextCancelUnblocks(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	ep, err := transport.NewEndpoint("ssq://peer/x.git")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() {
		res <- stream.Serve(ctx, s, transport.UploadPackServiceName, ep, server.NewServer(server.MapLoader{}))
	}()
	// Serve writes its ERR line; nobody reads, so it blocks until cancel closes the stream.
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-res:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve ignored context cancellation")
	}
}

func TestClose_IsIdempotent(t *testing.T) {
	var closes atomic.Int32
	tr := stream.NewClient(func(string, *transport.Endpoint, transport.AuthMethod) (io.ReadWriteCloser, error) {
		c, s := net.Pipe()
		go func() {
			var buf bytes.Buffer
			_, _ = io.Copy(&buf, s)
		}()
		return closeCounter{c, &closes}, nil
	})
	ep, err := transport.NewEndpoint("ssq://peer/x.git")
	require.NoError(t, err)
	sess, err := tr.NewUploadPackSession(ep, nil)
	require.NoError(t, err)
	_ = sess.Close()
	_ = sess.Close()
	require.Equal(t, int32(1), closes.Load())
}

type closeCounter struct {
	io.ReadWriteCloser
	n *atomic.Int32
}

func (c closeCounter) Close() error { c.n.Add(1); return c.ReadWriteCloser.Close() }
