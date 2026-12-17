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
	// A job that ran another tool has that tool's counts too, and one that did not has the line it always had.
	if err := os.Truncate(c.Console, 0); err != nil {
		t.Fatal(err)
	}
	turbo := Stats{Attached: true, Tools: ToolStats{Turbo: Counts{Hits: 2, Misses: 1, BytesRead: 614, BytesWritten: 9}}}
	if err := c.report(turbo); err != nil {
		t.Fatal(err)
	}
	want = `warpbuild-bazel-cache-stats {"attached":true,"attach_ms":0,"hits":0,"misses":0,"bytes_read":0,"bytes_written":0,` +
		`"entries_trimmed":0,"trim_days":0,"writer":false,"tools":{"turbo":{"hits":2,"misses":1,"bytes_read":614,"bytes_written":9}}}` + "\n"
	if b, err := os.ReadFile(c.Console); err != nil || string(b) != want {
		t.Fatalf("the console has %q, %v; want %q", b, err, want)
	}
	if err := os.Truncate(c.Console, 0); err != nil {
		t.Fatal(err)
	}
	both := Stats{Attached: true, Tools: ToolStats{Turbo: Counts{Hits: 1}, Nx: Counts{Misses: 3, BytesWritten: 70}}}
	if err := c.report(both); err != nil {
		t.Fatal(err)
	}
	want = `warpbuild-bazel-cache-stats {"attached":true,"attach_ms":0,"hits":0,"misses":0,"bytes_read":0,"bytes_written":0,` +
		`"entries_trimmed":0,"trim_days":0,"writer":false,"tools":{"turbo":{"hits":1,"misses":0,"bytes_read":0,"bytes_written":0},` +
		`"nx":{"hits":0,"misses":3,"bytes_read":0,"bytes_written":70}}}` + "\n"
	if b, err := os.ReadFile(c.Console); err != nil || string(b) != want {
		t.Fatalf("the console has %q, %v; want %q", b, err, want)
	}
	missing := Options{Console: filepath.Join(t.TempDir(), "ttyS0")}
	if err := missing.report(Stats{}); err == nil {
		t.Fatal("a report to a console that isn't there succeeded")
	}
	if _, err := os.Stat(missing.Console); !os.IsNotExist(err) {
		t.Fatalf("a report made the missing console as a file: %v", err)
	}
}
