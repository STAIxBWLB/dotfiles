package cli

import (
	"os"
	"testing"
)

// The caller's value, read before init clears it. A test reads it to know that
// the clearing was needed at all.
var callerDotfilesHome = os.Getenv("DOTFILES_HOME")

// Many tests set only HOME. With DOTFILES_HOME set by the caller they would
// read and write that home instead of their own temporary one.
func init() { _ = os.Unsetenv("DOTFILES_HOME") }

func TestCallerDotfilesHomeIsCleared(t *testing.T) {
	if home, ok := os.LookupEnv("DOTFILES_HOME"); ok {
		t.Fatalf("tests would use the caller's DOTFILES_HOME %q (was %q at start)", home, callerDotfilesHome)
	}
}
