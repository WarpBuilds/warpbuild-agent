package reapi

import (
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/grpc/status"
)

// EncodeAll is safe for concurrent use; a ByteStream read encodes at most readChunk bytes at a time.
var encoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(readChunk), zstd.WithZeroFrames(true))

var errBadZstd = errors.New("bad zstd data")

// The upload under a decoder fails only with statuses, so any other error is the data's.
type zstdReader struct{ dec *zstd.Decoder }

func (r zstdReader) Read(p []byte) (int, error) {
	n, err := r.dec.Read(p)
	if _, ok := status.FromError(err); !ok && err != io.EOF {
		err = fmt.Errorf("%w: %w", errBadZstd, err)
	}

	return n, err
}
