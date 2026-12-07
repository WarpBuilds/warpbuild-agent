package buildcache

import (
	"encoding/json"
	"io"
	"os"
)

const statsLine = "warpbuild-bazel-cache-stats "

var openConsole = func(path string) (io.WriteCloser, error) {
	return os.OpenFile(path, consoleFlags, 0)
}

func report(console string, s Stats) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := openConsole(console)
	if err != nil {
		return err
	}
	_, err = f.Write(append(append([]byte(statsLine), b...), '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	return err
}
