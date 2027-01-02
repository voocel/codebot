// Package testutil isolates tests from the user's codebot files.
package testutil

import (
	"io/fs"
	"runtime"
	"testing"
)

// SetHome covers both shell expansion and os.UserHomeDir on Windows.
func SetHome(t testing.TB, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

// PrivateFileMode is how os.Stat reports a 0600 file. Windows exposes
// only the read-only flag through the permission bits.
func PrivateFileMode() fs.FileMode {
	if runtime.GOOS == "windows" {
		return 0o666
	}
	return 0o600
}
