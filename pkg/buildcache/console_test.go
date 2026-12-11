package buildcache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReportLine(t *testing.T) {
	c := Options{Console: filepath.Join(t.TempDir(), "ttyS0")}
	if err := os.WriteFile(c.Console, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.report(Stats{Attached: true, AttachMS: 900, Hits: 3, Writer: true, AttachError: "timeout"}); err != nil {
		t.Fatal(err)
	}
	want := `warpbuild-bazel-cache-stats {"attached":true,"attach_ms":900,"hits":3,"misses":0,"bytes_read":0,` +
		`"bytes_written":0,"entries_trimmed":0,"trim_days":0,"writer":true,"attach_error":"timeout"}` + "\n"
	if b, err := os.ReadFile(c.Console); err != nil || string(b) != want {
		t.Fatalf("the console has %q, %v; want %q, the line sandboxd reads", b, err, want)
	}
	missing := Options{Console: filepath.Join(t.TempDir(), "ttyS0")}
	if err := missing.report(Stats{}); err == nil {
		t.Fatal("a report to a console that isn't there succeeded")
	}
	if _, err := os.Stat(missing.Console); !os.IsNotExist(err) {
		t.Fatalf("a report made the missing console as a file: %v", err)
	}
}
