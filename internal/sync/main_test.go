package sync

import (
	"fmt"
	"os"
	"testing"
)

// TestMain keeps tests from reading the developer's own T3 Code state.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "t3-empty-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("T3CODE_HOME", dir); err != nil {
		panic(err)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, "removing T3 test home:", err)
	}
	os.Exit(code)
}
