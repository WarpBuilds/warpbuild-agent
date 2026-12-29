package manager

import (
	"os"

	"golang.org/x/sys/windows"
)

const bootstrapHookName = "pre-bootstrap.ps1"

const bootstrapHookScript = `try {
    $marker = Join-Path $PSScriptRoot 'started'
    [IO.File]::WriteAllText($marker, $env:BUILDKITE_JOB_ID)
    [IO.File]::Delete($marker)
} catch {}
exit 0
`

func openBuildkiteMarker(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// os.OpenFile on Windows denies deletion until the manager closes its handle.
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}
