package cmd_test

import (
	"testing"

	"github.com/gobs/cmd"
	"github.com/gobs/cmd/plugins/controlflow"
	"github.com/gobs/cmd/plugins/json"
	"github.com/gobs/cmd/plugins/stats"
)

func newCmd() *cmd.Cmd {
	c := &cmd.Cmd{Silent: true}
	c.Init(controlflow.Plugin, json.Plugin, stats.Plugin)
	return c
}

func run(c *cmd.Cmd, lines ...string) {
	for _, l := range lines {
		c.OneCmd(l)
	}
}

func checkVar(t *testing.T, c *cmd.Cmd, name, want string) {
	t.Helper()
	if got, _ := c.GetVar(name); got != want {
		t.Errorf("%v: got %q, want %q", name, got, want)
	}
}

func TestAddSession(t *testing.T) {
	c := newCmd()
	c.AddSession(cmd.SessionCommand{Name: "put", Call: func(s *cmd.Session, line string) bool {
		s.SetVar("v", line)
		return false
	}})
	c.Commands["alias"] = c.Commands["put"]

	run(c, "put main")
	checkVar(t, c, "v", "main")

	// variables set in a goroutine are private, also when using an alias
	run(c, "go --start", "go put x", "go alias y", "go --wait")
	checkVar(t, c, "v", "main")

	run(c, "alias main2")
	checkVar(t, c, "v", "main2")

	// a regular command replaces the session one, and uses the main session
	c.Add(cmd.Command{Name: "put", Call: func(line string) bool {
		c.SetVar("v", "regular "+line)
		return false
	}})
	run(c, "go --start", "go put x", "go --wait")
	checkVar(t, c, "v", "regular x")
}

func TestOneCmdOverride(t *testing.T) {
	var lines []string

	c := &cmd.Cmd{OneCmd: func(line string) bool {
		lines = append(lines, line)
		return false
	}}
	c.Init()
	run(c, "a", "b c")

	if len(lines) != 2 || lines[0] != "a" || lines[1] != "b c" {
		t.Errorf("got %q", lines)
	}
}

func TestRecover(t *testing.T) {
	for _, quit := range []bool{true, false} {
		c := &cmd.Cmd{Silent: true, Recover: func(interface{}) bool { return quit }}
		c.Init(controlflow.Plugin)
		c.Add(cmd.Command{Name: "panic", Call: func(string) bool { panic("test") }})

		run(c, "function f panic")
		if stop := c.OneCmd("f"); stop != quit {
			t.Errorf("Recover returns %v: got %v", quit, stop)
		}
	}
}

func TestSeparateInstances(t *testing.T) {
	c1, c2 := newCmd(), newCmd()
	run(c1, "set v 1", "function f set r one")
	run(c2, "set v 2", "function f set -g r two", "f")

	checkVar(t, c1, "v", "1")
	checkVar(t, c1, "r", "")
	checkVar(t, c2, "v", "2")
	checkVar(t, c2, "r", "two")
}

func TestPluginResults(t *testing.T) {
	c := newCmd()
	run(c, "stats sum 1 2 3")
	checkVar(t, c, "result", "6")
	run(c, `json a=1`)
	checkVar(t, c, "error", "")
	run(c, `jsonpath a {"a":"x"}`)
	checkVar(t, c, "error", "")

	// the results are private to the goroutine
	run(c, "go --start", "go stats sum 10 20", "go --wait")
	checkVar(t, c, "result", "6")
}
