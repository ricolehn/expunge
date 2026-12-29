package testmail

import (
	"os"
	"os/exec"
	"testing"
)

// Delistd returns the path of the real Delistd program: $DELISTD_BIN, or the
// one in PATH. Without it the test is skipped, except where
// EXPUNGE_TEST_REQUIRE_DELISTD is set, as in the image's test stage.
func Delistd(t testing.TB) string {
	t.Helper()
	path := os.Getenv("DELISTD_BIN")
	if path == "" {
		path, _ = exec.LookPath("delistd")
	}
	if path == "" {
		if os.Getenv("EXPUNGE_TEST_REQUIRE_DELISTD") != "" {
			t.Fatal("no delistd program found, but EXPUNGE_TEST_REQUIRE_DELISTD is set")
		}
		t.Skip("needs the delistd program: set DELISTD_BIN")
	}
	return path
}

// New starts a fake account that stops with the test.
func New(t testing.TB) *Gmail {
	t.Helper()
	g, err := Start("ourexpunge@gmail.test", "app-password-1234")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Stop)
	return g
}
