package sync

import (
	"os"
	"testing"
)

// TestMain keeps tests from reading the developer's own T3 Code state.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "t3-empty-")
	if err != nil {
		panic(err)
	}
	os.Setenv("T3CODE_HOME", dir) //nolint:errcheck
	code := m.Run()
	os.RemoveAll(dir) //nolint:errcheck
	os.Exit(code)
}
