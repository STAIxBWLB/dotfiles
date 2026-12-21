package cli

import "testing"

// Read-only and preview paths must not write the ssh socket directory or
// start a master, so they never turn reuse on.
func TestRemoteReuseOffForReadOnlyPaths(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"remote", "status"}, false},
		{[]string{"remote", "run", "--dry-run"}, false},
		{[]string{"remote", "verify", "--dry-run"}, false},
		{[]string{"remote", "setup", "--dry-run"}, false},
		{[]string{"remote", "run", "--plan", "--json"}, false},
		{[]string{"remote", "verify", "--plan", "--json"}, false},
		{[]string{"remote", "job", "check"}, false},
		{[]string{"remote", "prune"}, false},
		{[]string{"remote", "prune", "--yes"}, true},
		{[]string{"remote", "run"}, true},
		{[]string{"remote", "verify"}, true},
		{[]string{"remote", "setup"}, true},
	}
	for _, c := range cases {
		root := NewRootCmd("test", "test")
		cmd, rest, err := root.Find(c.args)
		if err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if err := cmd.ParseFlags(rest); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if got := remoteReuseAllowed(cmd); got != c.want {
			t.Errorf("%v: reuse allowed = %v, want %v", c.args, got, c.want)
		}
	}
}
