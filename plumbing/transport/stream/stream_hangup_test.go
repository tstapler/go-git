package stream_test

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/plumbing/transport/stream"
	"github.com/stretchr/testify/require"
)

// serveBare serves service on s against an empty bare repository and returns
// the channel that receives Serve's result.
func serveBare(t *testing.T, ctx context.Context, s io.ReadWriteCloser, service string) <-chan error {
	t.Helper()
	p := newPeer(t)
	newBare(t, p, "x.git")
	ep, err := transport.NewEndpoint("ssq://peer/x.git")
	require.NoError(t, err)
	res := make(chan error, 1)
	go func() {
		res <- stream.Serve(ctx, s, service, ep, server.NewServer(server.NewFilesystemLoader(osfs.New(p.root))))
	}()
	return res
}

func wait(t *testing.T, res <-chan error) error {
	t.Helper()
	select {
	case err := <-res:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
		return nil
	}
}

// drainAdvertisement reads pkt-lines up to the first flush packet, so the
// server moves on to reading the request.
func drainAdvertisement(t *testing.T, c io.Reader) {
	t.Helper()
	for {
		var hdr [4]byte
		_, err := io.ReadFull(c, hdr[:])
		require.NoError(t, err)
		n, err := strconv.ParseUint(string(hdr[:]), 16, 16)
		require.NoError(t, err)
		if n == 0 {
			return
		}
		_, err = io.CopyN(io.Discard, c, int64(n)-4)
		require.NoError(t, err)
	}
}

func TestServe_ClientHangsUp_IsNotAnError(t *testing.T) {
	t.Parallel()
	for _, service := range []string{transport.UploadPackServiceName, transport.ReceivePackServiceName} {
		for name, send := range map[string]string{"nothing": "", "flush only": "0000"} {
			t.Run(service+"/"+name, func(t *testing.T) {
				t.Parallel()
				c, s := net.Pipe()
				res := serveBare(t, context.Background(), s, service)
				drainAdvertisement(t, c)
				if send != "" {
					_, err := c.Write([]byte(send))
					require.NoError(t, err)
				}
				require.NoError(t, c.Close())
				require.NoError(t, wait(t, res))
			})
		}
	}
}

func TestServe_ClientSentBadRequest_ReportsError(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]string{"junk": "0008junk"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, s := net.Pipe()
			res := serveBare(t, context.Background(), s, transport.UploadPackServiceName)
			drainAdvertisement(t, c)
			_, err := c.Write([]byte(send))
			require.NoError(t, err)
			require.NoError(t, c.Close())
			require.Error(t, wait(t, res))
		})
	}
}

// failingWriter makes the server's first write fail with a non-EOF error
// while the client has sent nothing.
type failingWriter struct {
	io.ReadWriteCloser
	err error
}

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestServe_NonEOFErrorBeforeAnyInput_IsReturned(t *testing.T) {
	t.Parallel()
	c, s := net.Pipe()
	defer c.Close()
	boom := errors.New("boom")
	res := serveBare(t, context.Background(), failingWriter{s, boom}, transport.UploadPackServiceName)
	require.ErrorIs(t, wait(t, res), boom)
}

func TestServe_CancelWhileClientSilent_ReturnsContextError(t *testing.T) {
	t.Parallel()
	c, s := net.Pipe()
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	res := serveBare(t, ctx, s, transport.UploadPackServiceName)
	drainAdvertisement(t, c) // the server now blocks reading a request that never comes
	cancel()
	require.ErrorIs(t, wait(t, res), context.Canceled)
}

type countCloser struct {
	io.ReadWriteCloser
	n *atomic.Int32
}

func (c countCloser) Close() error { c.n.Add(1); return c.ReadWriteCloser.Close() }

func TestServe_CancelClosesStreamOnce(t *testing.T) {
	t.Parallel()
	c, s := net.Pipe()
	defer c.Close()
	var closes atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	res := serveBare(t, ctx, countCloser{s, &closes}, transport.UploadPackServiceName)
	drainAdvertisement(t, c)
	cancel()
	require.Error(t, wait(t, res))
	require.Equal(t, int32(1), closes.Load())
}

func TestServe_NormalCompletionClosesStreamOnce(t *testing.T) {
	t.Parallel()
	c, s := net.Pipe()
	var closes atomic.Int32
	res := serveBare(t, context.Background(), countCloser{s, &closes}, transport.UploadPackServiceName)
	drainAdvertisement(t, c)
	require.NoError(t, c.Close())
	require.NoError(t, wait(t, res))
	require.Equal(t, int32(1), closes.Load())
}
