package digest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

type Digest struct {
	Hash [sha256.Size]byte
	Size int64
}

var Empty = Of(nil)

var ErrInvalid = errors.New("invalid digest")

func Of(b []byte) Digest { return Digest{Hash: sha256.Sum256(b), Size: int64(len(b))} }

func Parse(hash string, size int64) (Digest, error) {
	var d Digest
	if len(hash) != 2*sha256.Size {
		return d, fmt.Errorf("%w: hash %q is not 64 hex digits", ErrInvalid, hash)
	}
	if _, err := hex.Decode(d.Hash[:], []byte(hash)); err != nil {
		return d, fmt.Errorf("%w: hash %q: %w", ErrInvalid, hash, err)
	}
	if d.HashString() != hash {
		return d, fmt.Errorf("%w: hash %q is not lowercase", ErrInvalid, hash)
	}
	if size < 0 {
		return d, fmt.Errorf("%w: negative size %d", ErrInvalid, size)
	}
	d.Size = size

	return d, nil
}

func ParseSized(hash, size string) (Digest, error) {
	n, err := strconv.ParseInt(size, 10, 64)
	if err != nil || strconv.FormatInt(n, 10) != size {
		return Digest{}, fmt.Errorf("%w: size %q", ErrInvalid, size)
	}

	return Parse(hash, n)
}

func (d Digest) HashString() string { return hex.EncodeToString(d.Hash[:]) }

func (d Digest) String() string { return d.HashString() + "/" + strconv.FormatInt(d.Size, 10) }

func (d Digest) IsEmpty() bool { return d == Empty }
