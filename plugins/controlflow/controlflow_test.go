package controlflow_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gobs/cmd"
	"github.com/gobs/cmd/plugins/controlflow"
)

// runScript executes the script in a new interpreter and returns the output lines
// and the result of the "load" command (true if the program should terminate).
func runScript(t *testing.T, script string) ([]string, bool) {
	t.Helper()

	dir := t.TempDir()
	name := filepath.Join(dir, "script")
	if err := os.WriteFile(name, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()

	c := &cmd.Cmd{Silent: true}
	c.Init(controlflow.Plugin)
	c.Add(cmd.Command{"custom-stop", "returns true", func(string) bool { return true }, nil}) // unkeyed on purpose

	done := make(chan bool, 1)
	go func() { done <- c.OneCmd("load " + name) }()

	var stop bool
	select {
	case stop = <-done:
	case <-time.After(20 * time.Second):
		panic("script timed out: " + script)
	}

	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}

	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if l == "" || strings.HasPrefix(l, "start with") || strings.HasPrefix(l, "pool with") {
			continue
		}
		lines = append(lines, strings.TrimSpace(l))
	}
	return lines, stop
}

func TestScripts(t *testing.T) {
	tests := []struct {
		name, script, want string
		stop               bool
	}{
		// variables
		{name: "set in loop persists", script: "set last none\nrepeat --count=3 {\nset last $index\n}\necho $last $index.", want: "3 ."},
		{name: "incr in loop", script: "set n 0\nforeach (a b c) {\nset -incr n\n}\necho $n", want: "3"},
		{name: "loop in function is local", script: "function f {\nrepeat --count=2 {\nset x $index\n}\necho in=$x\n}\nf\necho out=$x.", want: "in=2|out=."},
		{name: "function set is local", script: "set v 1\nfunction f {\nset v 2\necho $v\n}\nf\necho $v", want: "2|1"},
		{name: "global", script: "function f {\nset -g v 2\n}\nf\necho $v", want: "2"},
		{name: "parent with same local name", script: "function f {\nset v local\nset -p v ret\n}\nset v orig\nf\necho $v", want: "ret"},
		{name: "parent is the caller", script: "function in {\nset -p v x\n}\nfunction out {\nin\necho out=$v\n}\nout\necho top=$v.", want: "out=x|top=."},
		{name: "parent from loop", script: "function f {\nrepeat --count=2 {\nset -p v $index\n}\n}\nf\necho $v", want: "2"},
		{name: "global incr ignores local", script: "set n 5\nfunction f {\nset n 100\nset -g -incr n\n}\nf\necho $n", want: "6"},
		{name: "local incr starts from visible", script: "set n 5\nfunction f {\nset -incr n\necho $n\n}\nf\necho $n", want: "6|5"},
		{name: "unset reports other scope", script: "set v 1\nfunction f {\nset -r v\n}\nf\necho $v", want: "v is not defined in this scope (use -g for global variables)|1"},
		{name: "self reference", script: "set a $$a\necho $a", want: "$a"},
		{name: "mutual reference", script: "set a $$b\nset b $$a\nset a $$b\necho done", want: "done"},
		{name: "indirect", script: "set name x\nset x 42\necho $($name)", want: "42"},
		{name: "invalid name", script: "set foo-bar=3\necho $bar.", want: `invalid variable name in "foo-bar=3"|.`},
		{name: "name=value", script: "set a=b=c\necho $a", want: "b=c"},
		{name: "invalid option", script: "set --bogus x 1", want: `invalid option --bogus in "--bogus x 1"`},
		{name: "octal", script: "set o 08\nset -incr o\nset p 010\nset -incr p\necho $o $p", want: "9 9"},

		// arguments
		{name: "shift", script: "function f {\nshift\necho $# [$*] $1 $2 [$3]\n}\nf a b c", want: "2 [b c] b c []"},
		{name: "shift last", script: "function f {\nshift\necho $# [$*] [$1]\n}\nf a", want: "0 [] []"},
		{name: "shift 0", script: "function f {\nshift 0\necho $# $*\n}\nf a b c", want: "3 a b c"},
		{name: "shift in loop", script: "function f {\nrepeat --count=$# {\necho $1\nshift\n}\n}\nf a b c", want: "a|b|c"},
		{name: "arguments are not inherited", script: "function in {\necho $# [$1]\n}\nfunction out {\nin\n}\nout a", want: "0 []"},

		// exit, return, break, stop
		{name: "exit in function", script: "function f {\nexit\n}\nf\necho no", stop: true},
		{name: "exit in nested blocks", script: "function f {\nrepeat --count=2 {\nif 1 {\nexit\n}\n}\n}\nrepeat --count=2 {\nf\necho no\n}\necho no", stop: true},
		{name: "return", script: "function f {\necho a\nreturn\necho no\n}\nf\necho b", want: "a|b"},
		{name: "return from loop", script: "function f {\nrepeat --count=3 {\nif (eq $index 2) return\necho $index\n}\necho no\n}\nf\necho b", want: "1|b"},
		{name: "return ends script", script: "echo a\nreturn\necho no", want: "a"},
		{name: "break", script: "repeat --count=3 {\nif (eq $index 2) {\nbreak\n}\necho $index\n}\necho b", want: "1|b"},
		{name: "break inner loop only", script: "foreach (a b) {\nset x $item\nrepeat --count=3 {\nbreak\n}\necho $x\n}", want: "a|b"},
		{name: "break doesn't cross functions", script: "function f {\nbreak\necho f\n}\nrepeat --count=2 f", want: "break outside of a loop|f|break outside of a loop|f"},
		{name: "break outside", script: "break\necho a", want: "break outside of a loop|a"},
		{name: "stop loop in function", script: "function f {\nrepeat --count=3 {\nstop\n}\necho after\n}\nf\necho b", want: "after|b"},
		{name: "stop function", script: "function f {\nstop\necho no\n}\nf\necho b", want: "b"},
		{name: "custom command works as stop", script: "repeat --count=3 {\ncustom-stop\n}\necho b", want: "b"},
		{name: "else", script: "if 0 {\necho no\n} else {\n// comment {\necho yes\n}\necho b", want: "yes|b"},

		// go
		{name: "invalid workers", script: "go --start 0\ngo --start foo\ngo --pool 2 0", want: `expected a positive number, got "0"|expected a positive number, got "foo"|expected a positive number, got "0"`},
		{name: "wait without start", script: "go --wait\necho end", want: "error: go --wait without a previous go --start or go --pool|end"},
		{name: "wait twice", script: "go --start\ngo --wait\ngo --wait", want: "error: go --wait without a previous go --start or go --pool"},
		{name: "go block", script: "go --start 2\ngo repeat --count=2 {\necho $index\n}\ngo --wait\necho end", want: "1|2|end"},
		{name: "go if else", script: "go --start 2\ngo if 0 {\necho no\n} else {\necho yes\n}\ngo --wait\necho end", want: "yes|end"},
		{name: "go one line loop", script: "go --start 2\ngo repeat --count=2 echo $index\ngo --wait\necho end", want: "1|2|end"},
		{name: "go variables are private", script: "set x 1\ngo --start 2\ngo set x 2\ngo --wait\necho $x\ngo --start 2\ngo set -g x 3\ngo --wait\necho $x", want: "1|3"},
		{name: "go copies locals", script: "function p echo l=$l\nfunction f {\nset l 1\ngo p\nset l 2\n}\ngo --start 2\nf\ngo --wait", want: "l=1"},
		{name: "go exit", script: "go --start 2\ngo exit\ngo --wait\necho end", want: "end"},
		{name: "go options in go", script: "function f {\ngo --wait\n}\ngo --start 2\ngo f\ngo --wait\necho end", want: "go options can't be used inside a go command|end"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines, stop := runScript(t, tt.script)
			if got := strings.Join(lines, "|"); got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
			if stop != tt.stop {
				t.Errorf("stop: got %v, want %v", stop, tt.stop)
			}
		})
	}
}

func TestGoSessions(t *testing.T) {
	const script = `
function w {
  set me $1
  repeat --count=20 {
    set last $index
    if (ne $me $1) echo BAD $me $1
    set -g -incr total
  }
  sleep 10ms
  echo $1-$me-$last
}
go %MODE% 4
foreach (a b c d e f g h) {
  go w $item
}
go --wait
echo total $total
`
	for _, mode := range []string{"--start", "--pool"} {
		t.Run(mode, func(t *testing.T) {
			lines, _ := runScript(t, strings.Replace(script, "%MODE%", mode, 1))
			if len(lines) == 0 || lines[len(lines)-1] != "total 160" {
				t.Fatalf("unexpected output %q", lines)
			}
			sort.Strings(lines)
			want := "a-a-20|b-b-20|c-c-20|d-d-20|e-e-20|f-f-20|g-g-20|h-h-20|total 160"
			if got := strings.Join(lines, "|"); got != want {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
}

// All the workers are busy starting other goroutines
func TestNestedGo(t *testing.T) {
	const script = `
function kid set -g -incr kids
function parent {
  sleep 10ms
  go kid
  go kid
}
go %MODE%
go parent
go parent
go --wait
echo $kids
`
	for _, mode := range []string{"--start 2", "--pool 2 1"} {
		t.Run(mode, func(t *testing.T) {
			lines, _ := runScript(t, strings.Replace(script, "%MODE%", mode, 1))
			if got := strings.Join(lines, "|"); got != "4" {
				t.Errorf("got %q, want 4", got)
			}
		})
	}
}

// Many short lived pools, updating a global counter (from the "hh" example)
func TestPoolCounter(t *testing.T) {
	const script = `
set cc 0
function do_request {
    echo req $*
    set -g -incr cc
}
repeat --count=100 {
    go --pool 10
    foreach (1 2 3 4 5 6 7 8 9 10) {
        go do_request $count / $item
    }
    go --wait
    echo WAIT $index $cc
}
`
	lines, _ := runScript(t, script)

	requests, waits := 0, 0
	for _, l := range lines {
		if strings.HasPrefix(l, "req ") {
			requests++
			continue
		}

		// all the requests for this iteration should be completed
		waits++
		if want := fmt.Sprintf("WAIT %d %d", waits, waits*10); l != want {
			t.Fatalf("got %q, want %q", l, want)
		}
	}
	if requests != 1000 || waits != 100 {
		t.Errorf("got %d requests and %d waits, want 1000 and 100", requests, waits)
	}
}

// More tasks than workers, with a local variable used before and after a sleep
// (from the "ll" and "zz" examples)
func TestWorkersLimit(t *testing.T) {
	const script = `
function secho {
  set l "$*"
  echo [[[ $l
  sleep 20ms
  echo $l ]]]
}
go %MODE%
repeat --count=3 {
  foreach (uno due tre quattro cinque sei sette otto nove dieci) {
    go secho $item
  }
}
go --wait
echo end
`
	for _, mode := range []string{"--start 5", "--pool 5"} {
		t.Run(mode, func(t *testing.T) {
			lines, _ := runScript(t, strings.Replace(script, "%MODE%", mode, 1))
			if len(lines) != 61 || lines[60] != "end" {
				t.Fatalf("got %d lines, want 61 with \"end\" as the last: %q", len(lines), lines)
			}

			running, max := 0, 0
			active := map[string]int{}
			for _, l := range lines[:60] {
				if name, ok := strings.CutPrefix(l, "[[[ "); ok {
					active[name]++
					running++
				} else if name, ok := strings.CutSuffix(l, " ]]]"); ok && active[name] > 0 {
					active[name]--
					running--
				} else {
					t.Fatalf("unexpected line %q", l)
				}
				if running > max {
					max = running
				}
			}
			if running != 0 {
				t.Errorf("%d tasks didn't complete", running)
			}
			if max < 2 || max > 5 {
				t.Errorf("got %d concurrent tasks, want 2 to 5", max)
			}
		})
	}
}
