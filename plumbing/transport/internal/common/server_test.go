package common

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/stretchr/testify/require"
)

func haveLines(t *testing.T, n int) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	e := pktline.NewEncoder(&buf)
	for i := 0; i < n; i++ {
		require.NoError(t, e.Encodef("have %040x\n", i+1))
	}
	require.NoError(t, e.EncodeString("done\n"))
	return &buf
}

func TestDecodeHaves_AtTheLimit_IsAccepted(t *testing.T) {
	t.Parallel()
	var h packp.UploadHaves
	require.NoError(t, decodeHaves(haveLines(t, maxHaves), &h))
	require.Len(t, h.Haves, maxHaves)
}

func TestDecodeHaves_BeyondTheLimit_IsRejected(t *testing.T) {
	t.Parallel()
	var h packp.UploadHaves
	err := decodeHaves(haveLines(t, maxHaves+1), &h)
	require.ErrorIs(t, err, ErrTooManyHaves)
	require.LessOrEqual(t, len(h.Haves), maxHaves, "must stop collecting at the limit")
}

func TestDecodeHaves_Malformed(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"have zz\n", "bogus\n"} {
		var buf bytes.Buffer
		require.NoError(t, pktline.NewEncoder(&buf).EncodeString(in))
		require.Error(t, decodeHaves(&buf, &packp.UploadHaves{}), fmt.Sprint(strings.TrimSpace(in)))
	}
}
