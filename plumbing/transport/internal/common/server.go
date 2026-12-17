package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/utils/ioutil"
)

// ServerCommand is used for a single server command execution.
type ServerCommand struct {
	Stderr io.Writer
	Stdout io.WriteCloser
	Stdin  io.Reader
}

func ServeUploadPack(cmd ServerCommand, s transport.UploadPackSession) (err error) {
	ioutil.CheckClose(cmd.Stdout, &err)

	ar, err := s.AdvertisedReferences()
	if err != nil {
		return err
	}

	if err := ar.Encode(cmd.Stdout); err != nil {
		return err
	}

	req := packp.NewUploadPackRequest()
	if err := req.Decode(cmd.Stdin); err != nil {
		return err
	}

	if err := decodeHaves(cmd.Stdin, &req.UploadHaves); err != nil {
		return err
	}

	var resp *packp.UploadPackResponse
	resp, err = s.UploadPack(context.TODO(), req)
	if err != nil {
		return err
	}

	return resp.Encode(cmd.Stdout)
}

// maxHaves bounds the "have" lines accepted from one client, so a peer cannot
// grow the server's memory without limit. Git clients send far fewer.
const maxHaves = 100_000

// ErrTooManyHaves is returned when a client sends more than maxHaves have lines.
var ErrTooManyHaves = errors.New("too many have lines")

// decodeHaves reads the "have" lines that follow the wants, up to the final
// "done". Flush packets between batches of haves are skipped.
func decodeHaves(r io.Reader, h *packp.UploadHaves) error {
	sc := pktline.NewScanner(r)
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case len(line) == 0:
		case bytes.HasPrefix(line, []byte("done")):
			return nil
		case bytes.HasPrefix(line, []byte("have ")):
			hex := string(bytes.TrimSpace(line[len("have "):]))
			if !plumbing.IsHash(hex) {
				return fmt.Errorf("malformed have line %q", line)
			}
			if len(h.Haves) >= maxHaves {
				return fmt.Errorf("%w: limit is %d", ErrTooManyHaves, maxHaves)
			}
			h.Haves = append(h.Haves, plumbing.NewHash(hex))
		default:
			return fmt.Errorf("unexpected line %q while reading haves", line)
		}
	}

	if err := sc.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func ServeReceivePack(cmd ServerCommand, s transport.ReceivePackSession) error {
	ar, err := s.AdvertisedReferences()
	if err != nil {
		return fmt.Errorf("internal error in advertised references: %s", err)
	}

	if err := ar.Encode(cmd.Stdout); err != nil {
		return fmt.Errorf("error in advertised references encoding: %s", err)
	}

	req := packp.NewReferenceUpdateRequest()
	if err := req.Decode(cmd.Stdin); err != nil {
		return fmt.Errorf("error decoding: %w", err)
	}

	rs, err := s.ReceivePack(context.TODO(), req)
	if rs != nil {
		if err := rs.Encode(cmd.Stdout); err != nil {
			return fmt.Errorf("error in encoding report status %s", err)
		}
	}

	if err != nil {
		return fmt.Errorf("error in receive pack: %w", err)
	}

	return nil
}
