// Package stream runs the git smart protocol over an arbitrary
// io.ReadWriteCloser, such as a multiplexed tunnel between two peers, with no
// ssh, http or git executable involved.
//
// The client side is a transport.Transport built from a Dialer. Register it
// for a URL scheme with client.InstallProtocol and Remote.Fetch, Remote.Push
// and Clone use it like any other transport. The server side, Serve, answers
// one upload-pack or receive-pack request on a stream using any
// transport.Transport that acts as a server, typically server.NewServer.
//
// The stream carries exactly what git-upload-pack and git-receive-pack
// exchange on stdin and stdout: the advertisement, then the request and
// response. Which service and which repository to serve are not part of the
// stream; the Dialer receives them and must hand them to the peer by its own
// means (for example by opening a tunnel channel named after them), and the
// peer passes them to Serve.
//
// Limits, shared with the file transport: the client sends all its haves and
// "done" in one round (no multi_ack negotiation rounds), and thin packs are
// neither requested nor produced. Side-band and side-band-64k are supported.
package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/internal/common"
	"github.com/go-git/go-git/v5/utils/ioutil"
)

// ErrNoHalfClose is returned when a push is attempted over a stream that
// cannot close its write side.
var ErrNoHalfClose = errors.New("stream: receive-pack needs a stream with CloseWrite")

// Dialer opens a stream to the peer that serves the given repository.
// service is transport.UploadPackServiceName or
// transport.ReceivePackServiceName. The returned stream is closed when the
// session ends.
//
// If the stream implements CloseWrite() error (as net.TCPConn and ssh channels
// do), it is called once the client has sent its request, so the peer sees end
// of input. Pushing needs this: receive-pack reads the packfile until end of
// input, so a receive-pack stream without CloseWrite is rejected up front
// rather than left to hang. Fetching sends an explicit "done" and works on
// any stream, such as net.Pipe.
type Dialer func(service string, ep *transport.Endpoint, auth transport.AuthMethod) (io.ReadWriteCloser, error)

// NewClient returns a transport.Transport whose sessions run over streams
// returned by dial.
func NewClient(dial Dialer) transport.Transport {
	return common.NewClient(commander{dial})
}

type commander struct{ dial Dialer }

func (c commander) Command(service string, ep *transport.Endpoint, auth transport.AuthMethod) (common.Command, error) {
	rwc, err := c.dial(service, ep, auth)
	if err != nil {
		return nil, err
	}
	if _, ok := rwc.(halfCloser); !ok && service == transport.ReceivePackServiceName {
		_ = rwc.Close()
		return nil, ErrNoHalfClose
	}
	return &command{rwc: rwc}, nil
}

type halfCloser interface{ CloseWrite() error }

// command adapts one stream to the command shape the protocol client expects:
// stdin and stdout are the two halves of the stream, stderr is always empty.
type command struct {
	rwc  io.ReadWriteCloser
	once sync.Once
	err  error
}

type stdin struct{ c *command }

func (s stdin) Write(p []byte) (int, error) { return s.c.rwc.Write(p) }

func (s stdin) Close() error {
	if cw, ok := s.c.rwc.(halfCloser); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (c *command) StdinPipe() (io.WriteCloser, error) { return stdin{c}, nil }
func (c *command) StdoutPipe() (io.Reader, error)     { return c.rwc, nil }
func (c *command) StderrPipe() (io.Reader, error)     { return strings.NewReader(""), nil }
func (c *command) Start() error                       { return nil }
func (c *command) Kill() error                        { return c.Close() }

func (c *command) Close() error {
	c.once.Do(func() { c.err = c.rwc.Close() })
	return c.err
}

// Serve answers one request of the given service on rwc and closes rwc.
// service is transport.UploadPackServiceName or
// transport.ReceivePackServiceName and ep names the repository; srv resolves
// them to a session (see server.NewServer). Cancelling ctx closes rwc, which
// unblocks a pending read or write.
//
// If the session cannot be opened, for example because the repository does not
// exist, Serve sends an "ERR" line to the client and returns the error.
func Serve(ctx context.Context, rwc io.ReadWriteCloser, service string, ep *transport.Endpoint, srv transport.Transport) (err error) {
	defer ioutil.CheckClose(rwc, &err)
	stop := context.AfterFunc(ctx, func() { _ = rwc.Close() })
	defer stop()

	head := &headReader{r: rwc}
	cmd := common.ServerCommand{Stdin: head, Stdout: ioutil.WriteNopCloser(rwc)}

	switch service {
	case transport.UploadPackServiceName:
		s, err := srv.NewUploadPackSession(ep, nil)
		if err != nil {
			return refuse(rwc, err)
		}
		return head.ignoreHangUp(common.ServeUploadPack(cmd, s))
	case transport.ReceivePackServiceName:
		s, err := srv.NewReceivePackSession(ep, nil)
		if err != nil {
			return refuse(rwc, err)
		}
		return head.ignoreHangUp(common.ServeReceivePack(cmd, s))
	default:
		return refuse(rwc, fmt.Errorf("unsupported service %q", service))
	}
}

// headReader remembers the first bytes the client sent, to tell a client that
// hung up without a request from one that sent a bad request. It is not a
// Closer on purpose: the receive-pack decoder closes its input after the
// packfile, which would cut the stream before the report status is written.
type headReader struct {
	r    io.Reader
	head []byte
}

func (h *headReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if room := len(pktline.FlushPkt) - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(n, room)]...)
	}
	return n, err
}

// ignoreHangUp maps err to nil when the client sent nothing or only a flush
// packet, as it does when it finds nothing to fetch or push.
func (h *headReader) ignoreHangUp(err error) error {
	if err != nil && (len(h.head) == 0 || bytes.Equal(h.head, pktline.FlushPkt)) {
		return nil
	}
	return err
}

// refuse reports err to the client as an ERR packet line. The text of a
// missing repository uses wording the protocol client recognizes.
func refuse(w io.Writer, err error) error {
	msg := err.Error()
	if errors.Is(err, transport.ErrRepositoryNotFound) {
		msg = "no such repository"
	}
	if e := pktline.NewEncoder(w).Encodef("ERR %s\n", msg); e != nil {
		return errors.Join(err, e)
	}
	return err
}
