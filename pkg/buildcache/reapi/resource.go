package reapi

import (
	"errors"
	"slices"
	"strings"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

func badResource(name, why string) error {
	return status.Errorf(codes.InvalidArgument, "resource name %q: %s", name, why)
}

func parseResource(name string, upload bool) (d digest.Digest, c repb.Compressor_Value, err error) {
	segs := strings.Split(name, "/")
	i := slices.IndexFunc(segs, func(s string) bool { return s == "uploads" || s == "blobs" || s == "compressed-blobs" })
	if i < 0 || upload != (segs[i] == "uploads") {
		return d, c, badResource(name, "want [instance/]blobs/..., after uploads/{uuid}/ for writes only")
	}
	if upload {
		if i+1 >= len(segs) || segs[i+1] == "" {
			return d, c, badResource(name, "no upload id")
		}
		i += 2
	}
	c, rest, err := blobPath(segs[i:])
	if err != nil {
		return d, c, badResource(name, err.Error())
	}
	if len(rest) < 2 || (!upload && len(rest) != 2) {
		return d, c, badResource(name, "want .../{hash}/{size}")
	}
	if d, err = digest.ParseSized(rest[0], rest[1]); err != nil {
		return d, c, badResource(name, err.Error())
	}

	return d, c, nil
}

func blobPath(segs []string) (repb.Compressor_Value, []string, error) {
	c := repb.Compressor_IDENTITY
	switch {
	case len(segs) > 0 && segs[0] == "blobs":
		segs = segs[1:]
	case len(segs) > 1 && segs[0] == "compressed-blobs" && segs[1] == "zstd":
		c, segs = repb.Compressor_ZSTD, segs[2:]
	case len(segs) > 0 && segs[0] == "compressed-blobs":
		return c, nil, errors.New("only zstd compressed blobs are served")
	default:
		return c, nil, errors.New("no blobs")
	}
	if len(segs) > 0 && segs[0] == "sha256" {
		segs = segs[1:]
	}

	return c, segs, nil
}
