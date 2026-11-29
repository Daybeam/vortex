//go:build windows

package core

import (
	"os/exec"
	"testing"
)

func createTestDirectoryLink(t *testing.T, target, link string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("directory junction unavailable: %v: %s", err, out)
	}
}
