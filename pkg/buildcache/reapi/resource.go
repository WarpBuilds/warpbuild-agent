package reapi

import (
	"errors"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/warpbuilds/warpbuild-agent/pkg/buildcache/digest"
)

type resource struct {
	d digest.Digest
}

func badResource(name, why string) error {
	return status.Errorf(codes.InvalidArgument, "resource name %q: %s", name, why)
}

func parseResource(name string, upload bool) (resource, error) {
	var r resource
	segs := strings.Split(name, "/")
	i := slices.IndexFunc(segs, func(s string) bool { return s == "uploads" || s == "blobs" || s == "compressed-blobs" })
	if i < 0 || upload != (segs[i] == "uploads") {
		return r, badResource(name, "want [instance/]blobs/..., after uploads/{uuid}/ for writes only")
	}
	if upload {
		if i+1 >= len(segs) || segs[i+1] == "" {
			return r, badResource(name, "no upload id")
		}
		i += 2
	}
	rest, err := blobPath(segs[i:])
	if err != nil {
		return r, badResource(name, err.Error())
	}
	if len(rest) < 2 || (!upload && len(rest) != 2) {
		return r, badResource(name, "want .../{hash}/{size}")
	}
	d, err := digest.ParseSized(rest[0], rest[1])
	if err != nil {
		return r, badResource(name, err.Error())
	}
	r.d = d

	return r, nil
}

func blobPath(segs []string) ([]string, error) {
	switch {
	case len(segs) > 0 && segs[0] == "blobs":
		segs = segs[1:]
	case len(segs) > 0 && segs[0] == "compressed-blobs":
		return nil, errors.New("compressed blobs are not served")
	default:
		return nil, errors.New("no blobs")
	}
	if len(segs) > 0 && segs[0] == "sha256" {
		segs = segs[1:]
	}

	return segs, nil
}
