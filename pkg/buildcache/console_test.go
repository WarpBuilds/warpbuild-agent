package buildcache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReportLine(t *testing.T) {
	c := newConsole(t)
	if err := report(c.path, Stats{Attached: true, AttachMS: 900, Hits: 3, Writer: true, AttachError: "refused"}); err != nil {
		t.Fatal(err)
	}
	want := `warpbuild-bazel-cache-stats {"attached":true,"attach_ms":900,"hits":3,"misses":0,"bytes_read":0,` +
		`"bytes_written":0,"entries_trimmed":0,"trim_days":0,"writer":true,"attach_error":"refused"}` + "\n"
	if b, err := os.ReadFile(c.path); err != nil || string(b) != want {
		t.Fatalf("the console has %q, %v; want %q, the line sandboxd reads", b, err, want)
	}
	missing := filepath.Join(t.TempDir(), "ttyS0")
	if err := report(missing, Stats{}); err == nil {
		t.Fatal("a report to a console that isn't there succeeded")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("a report made the missing console as a file: %v", err)
	}
}
