package controlflow

import (
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gobs/args"
	"github.com/gobs/cmd"
	"github.com/gobs/cmd/internal"
	"github.com/gobs/pretty"
	"github.com/gobs/simplejson"
	"github.com/gobs/sortedmap"
)

type controlFlow struct {
	cmd.Plugin

	cmd *cmd.Cmd
	ctx *internal.Context // context of the main session (only for the completers)

	_oneCmd    func(*cmd.Session, string) bool
	_help      func(string) bool
	_interrupt func(os.Signal) bool

	functions map[string][]string

	loops atomic.Int32 // number of active loops, in all sessions

	sync.RWMutex // protects functions
}

type loop struct {
	start, end, step, Index int64
}

func newLoop(count int64) (l *loop) {
	switch {
	case count > 0:
		l = &loop{start: 1, end: count, step: 1}

	case count < 0:
		l = &loop{start: -count, end: 1, step: -1}
	}

	return
}

func (l *loop) Next() bool {
	if l == nil || l.Index == l.end {
		return false
	}

	if l.Index == 0 {
		l.Index = l.start
	} else {
		l.Index += l.step
	}

	return true
}

func parseWait(line string) (wait time.Duration) {
	w, err := strconv.Atoi(line)
	if err == nil {
		wait = time.Duration(w) * time.Second
	} else {
		wait, _ = time.ParseDuration(line)
	}

	return
}

var (
	Plugin = &controlFlow{}

	reArg       = regexp.MustCompile(`\$(\w+|\(\w+\)|\(env.\w+\)|[\*#]|\([\*#]\))`) // $var or $(var)
	reVarAssign = regexp.MustCompile(`(?s)^(\w+)=(.*)$`)                            // name=value
)

func (cf *controlFlow) functionNames() (names []string, max int) {
	cf.RLock()
	defer cf.RUnlock()

	for name := range cf.functions {
		names = append(names, name)
		if len(name) > max {
			max = len(name)
		}
	}
	sort.Strings(names)
	return
}

func (cf *controlFlow) getFunction(name string) (body []string, ok bool) {
	cf.RLock()
	defer cf.RUnlock()

	body, ok = cf.functions[name]
	return
}

func (cf *controlFlow) setFunction(name string, body []string) {
	cf.Lock()
	defer cf.Unlock()

	cf.functions[name] = body
}

func (cf *controlFlow) deleteFunction(name string) (ok bool) {
	cf.Lock()
	defer cf.Unlock()

	_, ok = cf.functions[name]
	delete(cf.functions, name)
	return
}

func (cf *controlFlow) sleepInterrupted(wait time.Duration) bool {
	for ; wait > time.Second; wait -= time.Second {
		time.Sleep(time.Second)
		if cf.cmd.Interrupted() {
			return true
		}
	}

	if wait > 0 {
		time.Sleep(wait)
	}

	return cf.cmd.Interrupted()
}

func (cf *controlFlow) command_function(s *cmd.Session, line string) (stop bool) {
	// function
	if line == "" {
		names, _ := cf.functionNames()

		if len(names) == 0 {
			fmt.Println("no functions")
		} else {
			fmt.Println("functions:")
			for _, fn := range names {
				fmt.Println(" ", fn)
			}
		}
		return
	}

	parts := strings.SplitN(line, " ", 2)
	// function name
	if len(parts) == 1 {
		fn := parts[0]
		body, ok := cf.getFunction(fn)
		if !ok {
			fmt.Println("no function", fn)
		} else {
			fmt.Println("function", fn, "{")
			for _, l := range body {
				fmt.Println(" ", l)
			}
			fmt.Println("}")
		}
		return
	}

	// function name body
	fname, body := parts[0], strings.TrimSpace(parts[1])
	if body == "--delete" {
		if cf.deleteFunction(fname) {
			fmt.Println("function", fname, "deleted")
		} else {
			fmt.Println("no function", fname)
		}

		return
	}

	lines, _, err := s.Context().ReadBlock(body, "", cf.cmd.ContinuationPrompt)
	if err != nil {
		fmt.Println(err)
		return true
	}

	cf.setFunction(fname, lines)
	return
}

type opType int

const (
	opNone = iota
	opSet
	opRemove
	opIncr
	opDecr
)

func (cf *controlFlow) command_variable(s *cmd.Session, aline string) (stop bool) {
	options, line := args.GetOptions(aline)

	scope := internal.InvalidScope // not specified: same as local
	var op = opSet

	for _, opt := range options {
		switch opt {
		case "-g", "--global":
			scope = internal.GlobalScope

		case "-p", "--parent", "--return":
			scope = internal.ParentScope

		case "-r", "-rm", "--remove", "-u", "--unset":
			op = opRemove

		case "-i", "-incr", "--incr":
			op = opIncr

		case "-d", "-decr", "--decr":
			op = opDecr

		default:
			fmt.Printf("invalid option %v in %q\n", opt, aline)
			return
		}
	}

	// var
	if len(line) == 0 {
		if scope != internal.InvalidScope {
			fmt.Printf("invalid use of %v scope option in %q\n", scope, aline)
			return
		}

		for _, kv := range sortedmap.AsSortedMap(s.Context().GetAllVars()) {
			fmt.Println(" ", kv)
		}

		return
	}

	parts := args.GetArgsN(line, 2) // [ name, value ]
	if len(parts) == 1 {            // see if it's name=value
		matches := reVarAssign.FindStringSubmatch(line)
		if len(matches) > 0 { // [name=var name =var var]
			parts = []string{matches[1], matches[2]}
		} else if strings.Contains(line, "=") {
			fmt.Printf("invalid variable name in %q\n", line)
			return
		}
	}

	name := parts[0]

	// var name value
	if len(parts) == 2 {
		if op != opSet {
			fmt.Printf("invalid option with name and value in %q\n", aline)
			return
		}

		var oldv interface{} = cmd.NoVar
		if cur, ok := s.Context().GetVar(name); ok {
			oldv = cur
		}

		if newv := cf.cmd.OnChange(name, oldv, parts[1]); newv == cmd.NoVar {
			s.Context().UnsetVar(name, scope)
		} else {
			s.Context().SetVar(name, newv, scope)
		}
		return
	}

	// var -r|-incr|-decr name|
	switch op {
	case opRemove:
		var oldv interface{} = cmd.NoVar
		if cur, ok := s.Context().GetVar(name); ok {
			oldv = cur
		}

		if newv := cf.cmd.OnChange(name, oldv, cmd.NoVar); newv == cmd.NoVar {
			if !s.Context().UnsetVar(name, scope) && oldv != cmd.NoVar {
				fmt.Printf("%v is not defined in this scope (use -g for global variables)\n", name)
			}
		} else {
			s.Context().SetVar(name, newv, scope)
		}
		return

	case opIncr:
		s.Context().UpdateVar(name, scope, func(cur string) interface{} {
			v, _ := parseInt(cur)
			return v + 1
		})
		return

	case opDecr:
		s.Context().UpdateVar(name, scope, func(cur string) interface{} {
			v, _ := parseInt(cur)
			return v - 1
		})
		return
	}

	// var name
	if scope != internal.InvalidScope {
		fmt.Printf("invalid use of %v scope option in %q\n", scope, aline)
		return
	}

	value, ok := s.Context().GetVar(name)
	if ok {
		fmt.Println(name, "=", value)
	}
	return
}

func (cf *controlFlow) command_shift(s *cmd.Session, line string) (stop bool) {
	start := 1
	args := args.GetArgs(line)
	if len(args) > 1 {
		fmt.Println("too many arguments")
		return
	}

	if len(args) == 1 {
		if n, err := parseInt(args[0]); err != nil {
			fmt.Println(err)
			return
		} else {
			start = n
		}
	}

	s.Context().ShiftArgs(start)
	return
}

// maxExpand is the maximum depth for variables that refer to other variables
const maxExpand = 10

func (cf *controlFlow) expandVariables(s *cmd.Session, line string) string {
	line = strings.Replace(line, "$$", "💲", -1) // replace $$ with fat $

	// The value of a variable can contain other variables, that also need to be expanded,
	// but limit the depth since they could refer to each other.
	for depth := 0; depth < maxExpand; depth++ {
		// fmt.Println("before expand:", line)
		found := false
		before := line

		line = reArg.ReplaceAllStringFunc(line, func(match string) string {
			found = true

			// ReplaceAll doesn't return submatches so we need to cleanup
			arg := strings.TrimLeft(match, "$(")
			arg = strings.TrimRight(arg, ")")

			if strings.HasPrefix(arg, "env.") {
				return os.Getenv(arg[4:])
			}

			v, _ := s.Context().GetVar(arg)
			return v
		})

		// fmt.Println("after expand:", line)
		if !found || line == before {
			break
		}
	}

	line = strings.Replace(line, "💲", "$", -1) // restore and unescape
	return line
}

func (cf *controlFlow) command_conditional(s *cmd.Session, line string) (stop bool) {
	negate := false

	if strings.HasPrefix(line, "!") { // negate condition
		negate = true
		line = line[1:]
	}

	if len(line) == 0 {
		fmt.Println("missing condition")
		return
	}

	parts := args.GetArgsN(line, 2) // [ condition, body ]
	if len(parts) != 2 {
		fmt.Println("missing body")
		return
	}

	res, err := cf.evalConditional(parts[0])
	if err != nil {
		fmt.Println(err)
		return true
	}

	trueBlock, falseBlock, err := s.Context().ReadBlock(parts[1], "else", cf.cmd.ContinuationPrompt)
	if err != nil {
		fmt.Println(err)
		return true
	}

	if negate {
		res = !res
	}

	if res {
		stop = s.RunBlock("", trueBlock, nil, false)
	} else {
		stop = s.RunBlock("", falseBlock, nil, false)
	}

	return
}

func compare(args []string, num bool) (int, error) {
	l := len(args)

	if l > 2 || (num && l != 2) {
		return 0, fmt.Errorf("expected 2 arguments, got %v", len(args))
	}

	var arg1, arg2 string

	if l > 0 {
		arg1 = args[0]
	}
	if l > 1 {
		arg2 = args[1]
	}

	if num {
		n1, _ := parseInt(arg1)
		n2, _ := parseInt(arg2)
		return n1 - n2, nil
	} else {
		return strings.Compare(arg1, arg2), nil
	}
}

func boolValue(v string) bool {
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}

	return v != ""
}

func (cf *controlFlow) evalConditional(line string) (res bool, err error) {
	if strings.HasPrefix(line, "(") && strings.HasSuffix(line, ")") { // (condition arg1 arg2...)
		line = line[1:]
		line = line[:len(line)-1]
		args := args.GetArgs(line)
		if len(args) == 0 {
			return false, fmt.Errorf("invalid condition: %q", line)
		}

		cond, args := args[0], args[1:]
		nargs := len(args)

		var cres int

		switch cond {
		case "z":
			switch nargs {
			case 0:
				res = true

			case 1:
				res = len(args[0]) == 0

			default:
				err = fmt.Errorf("expected 1 argument, got %v", nargs)
			}
		case "n":
			switch nargs {
			case 0:
				res = false

			case 1:
				res = len(args[0]) != 0

			default:
				res = true
			}
		case "t":
			switch nargs {
			case 0:
				res = false

			case 1:
				res = boolValue(args[0])

			default:
				res = true
			}
		case "f":
			switch nargs {
			case 0:
				res = true

			case 1:
				res = !boolValue(args[0])

			default:
				res = false
			}
		case "eq":
			cres, err = compare(args, false)
			res = cres == 0
		case "ne":
			cres, err = compare(args, false)
			res = cres != 0
		case "gt":
			cres, err = compare(args, false)
			res = cres > 0
		case "gte":
			cres, err = compare(args, false)
			res = cres >= 0
		case "lt":
			cres, err = compare(args, false)
			res = cres < 0
		case "lte":
			cres, err = compare(args, false)
			res = cres <= 0
		case "eq#":
			cres, err = compare(args, true)
			res = cres == 0
		case "ne#":
			cres, err = compare(args, true)
			res = cres != 0
		case "gt#":
			cres, err = compare(args, true)
			res = cres > 0
		case "gte#":
			cres, err = compare(args, true)
			res = cres >= 0
		case "lt#":
			cres, err = compare(args, true)
			res = cres < 0
		case "lte#":
			cres, err = compare(args, true)
			res = cres <= 0
		case "startswith":
			switch nargs {
			case 0:
				err = fmt.Errorf("expected 2 argument, got 0")

			case 1:
				res = false

			case 2:
				res = strings.HasPrefix(args[1], args[0])
			}
		case "endswith":
			switch nargs {
			case 0:
				err = fmt.Errorf("expected 2 argument, got 0")

			case 1:
				res = false

			case 2:
				res = strings.HasSuffix(args[1], args[0])
			}
		case "contains":
			switch nargs {
			case 0:
				err = fmt.Errorf("expected 2 argument, got 0")

			case 1:
				res = false

			case 2:
				res = strings.Contains(args[1], args[0])
			}
		default:
			err = fmt.Errorf("invalid condition: %q", line)
		}
	} else if len(line) == 0 || line == "0" {
		res = false
	} else {
		res = true
	}

	return
}

func parseInt64(v string) (int64, error) {
	if strings.HasPrefix(v, "0x") {
		return strconv.ParseInt(v[2:], 16, 64)
	}

	if strings.HasPrefix(v, "0") {
		if i, err := strconv.ParseInt(v, 8, 64); err == nil {
			return i, nil
		}
		// not octal (i.e. 08)
	}

	return strconv.ParseInt(v, 10, 64)
}

func parseInt(v string) (int, error) {
	i, err := parseInt64(v)
	return int(i), err
}

func parseFloat(v string) (float64, error) {
	return strconv.ParseFloat(v, 64)
}

func intString(v int64, base int) string {
	if base == 0 {
		base = 10
	}

	return strconv.FormatInt(v, base)
}

func floatString(v float64) string {
	s := strconv.FormatFloat(v, 'f', 3, 64)
	return strings.TrimSuffix(s, ".000")
}

const expr_help = `expr operator operands...

operators:
  +|-|*|/ number number
  round [up|down] number
  rand max [base]
  upper string
  lower string
  trim string
  substr start:end string
  re|regex|regexp expr string
  or first rest`

func (cf *controlFlow) command_expression(s *cmd.Session, aline string) (stop bool) {
	parts := args.GetArgsN(aline, 2) // [ op, arg1 ]
	if len(parts) != 2 {
		fmt.Println("usage:", expr_help)
		return
	}

	op, line := parts[0], parts[1]

	var res interface{}

	switch op {
	case "hex": // hex number...
		var li []string

		for _, n := range args.GetArgs(line) {
			i, _ := parseInt64(n)
			li = append(li, intString(i, 16))
		}

		res = strings.Join(li, " ")

	case "round": // [up|down] number
		roundFunction := func(n float64) float64 {
			f := math.Floor(n)
			if n-f > 0.5 {
				return math.Ceil(n)
			}

			return f
		}

		if strings.HasPrefix(line, "up ") {
			roundFunction = math.Ceil
			line = strings.TrimSpace(line[3:])
		} else if strings.HasPrefix(line, "down ") {
			roundFunction = math.Floor
			line = strings.TrimSpace(line[5:])
		}

		n, err := parseFloat(line)
		if err != nil {
			fmt.Println("not a number")
			return
		}

		res = floatString(roundFunction(n))

	case "rand":
		parts := args.GetArgs(line) // [ max, base ]
		if len(parts) > 2 {
			fmt.Println("usage: rand max [base]")
			return
		}

		neg := false
		base := 10

		max, err := parseInt64(parts[0])
		if err != nil || max == 0 {
			max = math.MaxInt64
		} else if max < 0 {
			neg = true
			max = -max
		}

		if len(parts) == 2 {
			base, err = parseInt(parts[1])
			if err != nil {
				fmt.Println("base should be a number")
				return
			}

			if base <= 0 {
				base = 10
			} else if base > 36 {
				base = 36
			}
		}

		r := rand.Int63n(max)
		if neg {
			r = -r
		}
		res = intString(r, base)

	case "+", "-", "*", "/":
		parts := args.GetArgs(line) // [ arg1, arg2 ]
		if len(parts) != 2 {
			fmt.Println("usage:", op, "arg1 arg2")
			return
		}

		n1, err := parseFloat(parts[0])
		if err != nil {
			fmt.Println("not a number:", parts[0])
			return
		}

		n2, err := parseFloat(parts[1])
		if err != nil {
			fmt.Println("not a number:", parts[1])
			return
		}

		if op == "+" {
			n1 += n2
		} else if op == "-" {
			n1 -= n2
		} else if op == "*" {
			n1 *= n2
		} else if op == "/" {
			n1 /= n2
		}
		res = floatString(n1)

	case "upper":
		res = strings.ToUpper(line)

	case "lower":
		res = strings.ToLower(line)

	case "trim":
		res = strings.TrimSpace(line)

	case "substr":
		parts := args.GetArgsN(line, 2) // [ start:end, line ]
		if len(parts) == 0 {
			fmt.Println("usage: substr start:end line")
			return
		}

		if len(parts) == 1 { // empty line ?
			line = ""
		} else {
			line = parts[1]
		}

		srange := parts[0]
		var start, end int

		if !strings.Contains(srange, ":") {
			fmt.Println("expected start:end, got", srange)
			return
		}

		parts = strings.Split(srange, ":")

		start, _ = parseInt(parts[0])
		if start < 0 {
			start = len(line) + start
		}
		if start < 0 {
			start = 0
		} else if start > len(line) {
			start = len(line)
		}

		if parts[1] == "" { // start:
			end = len(line)
		} else {
			end, _ = parseInt(parts[1])
		}

		if end < 0 {
			end = start + len(line) + end
		}

		if end < start {
			end = start
		} else if end > len(line) {
			end = len(line)
		}

		res = line[start:end]

	case "split":
		parts := args.GetArgsN(line, 2) // [ sep, line ]
		if len(parts) == 0 {
			fmt.Println("usage: split sep line")
			return
		}

		if len(parts) == 1 { // empty line ?
			res = ""
		} else {
			res = fmt.Sprintf("%q", strings.Split(parts[1], parts[0]))
		}

	case "re", "regex", "regexp":
		parts := args.GetArgsN(line, 2) // [ regexp, line ]
		if len(parts) == 0 {
			fmt.Println("usage: re expr line")
			return
		}

		if len(parts) == 1 { // empty line ?
			res = ""
			break
		}

		re, err := regexp.Compile(parts[0])
		if err != nil {
			fmt.Println(err)
			return
		}

		parts = re.FindStringSubmatch(parts[1])
		switch len(parts) {
		case 0: // no results
			res = ""
		case 1: // no submatches
			res = parts[0]
		case 2: // one submatch
			res = parts[1]
		default:
			res = fmt.Sprintf("%q", parts[1:])
		}

	case "or":
		parts := args.GetArgsN(line, 2) // [ head, remain ]
		switch len(parts) {
		case 0:
			res = ""

		case 1:
			res = parts[0]

		case 2:
			if len(parts[0]) > 0 {
				res = parts[0]
			} else {
				res = parts[1]
			}
		}

	default:

		fmt.Printf("invalid operator: %v in %q\n", op, aline)
		return
	}

	if !s.SilentResult() {
		fmt.Println(res)
	}

	s.SetVar("result", res)
	return
}

func getList(line string) []interface{} {
	if strings.HasPrefix(line, "[") {
		j, err := simplejson.LoadString(line)
		if err == nil {
			return j.MustArray()
		}

		line = line[1:]
		if strings.HasSuffix(line, "]") {
			line = line[:len(line)-1]
		}
	} else if strings.HasPrefix(line, "(") {
		line = line[1:]
		if strings.HasSuffix(line, ")") {
			line = line[:len(line)-1]
		}
	}

	arr := args.GetArgs(line)
	iarr := make([]interface{}, len(arr))
	for i, v := range arr {
		iarr[i] = v
	}
	return iarr
}

// runLoop executes the block until next returns false. next should also set the loop variables.
func (cf *controlFlow) runLoop(s *cmd.Session, block []string, wait time.Duration, count interface{}, next func() bool) (stop bool) {
	ctx := s.Context()

	ctx.PushBlockScope()
	defer ctx.PopScope()

	ctx.SetBlockVar("count", count)

	ctx.Loops++
	cf.loops.Add(1)

	defer func() {
		ctx.Loops--
		cf.loops.Add(-1)
	}()

	for first := true; next(); first = false {
		if wait > 0 && !first && cf.sleepInterrupted(wait) {
			break
		}

		if s.RunBlock("", block, nil, false) {
			if ctx.Flow == internal.FlowReturn || ctx.Flow == internal.FlowExit {
				return true
			}

			ctx.Flow = internal.FlowNone // the loop is done, but the caller should continue
			break
		}

		if cf.cmd.Interrupted() {
			break
		}
	}

	return false
}

func (cf *controlFlow) command_repeat(s *cmd.Session, line string) (stop bool) {
	count := int64(math.MaxInt64) // almost forever
	wait := time.Duration(0)      // no wait
	arg := ""

	for {
		if strings.HasPrefix(line, "-") {
			// some options
			parts := strings.SplitN(line, " ", 2)
			if len(parts) < 2 {
				// no command
				fmt.Println("nothing to repeat")
				return
			}

			arg, line = parts[0], strings.TrimSpace(parts[1])
			if arg == "--" {
				break
			}

			if strings.HasPrefix(arg, "--count=") {
				arg = cf.expandVariables(s, arg)
				count, _ = strconv.ParseInt(arg[8:], 10, 64)
			} else if strings.HasPrefix(arg, "--wait=") {
				arg = cf.expandVariables(s, arg)
				wait = parseWait(arg[7:])
			} else {
				// unknown option
				fmt.Println("invalid option", arg)
				return
			}
		} else {
			break
		}
	}

	block, _, err := s.Context().ReadBlock(line, "", cf.cmd.ContinuationPrompt)
	if err != nil {
		fmt.Println(err)
		return
	}

	l := newLoop(count)

	return cf.runLoop(s, block, wait, count, func() bool {
		if !l.Next() {
			return false
		}

		s.Context().SetBlockVar("index", l.Index)
		return true
	})
}

func (cf *controlFlow) command_foreach(s *cmd.Session, line string) (stop bool) {
	arg := ""
	wait := time.Duration(0) // no wait

	for {
		if strings.HasPrefix(line, "-") {
			// some options
			parts := strings.SplitN(line, " ", 2)
			if len(parts) < 2 {
				// no command
				return
			}

			arg, line = parts[0], strings.TrimSpace(parts[1])
			if arg == "--" {
				break
			}

			if strings.HasPrefix(arg, "--wait=") {
				arg = cf.expandVariables(s, arg)
				wait = parseWait(arg[7:])
			} else {
				// unknown option
				fmt.Println("invalid option", arg)
				return
			}
		} else {
			break
		}
	}

	parts := args.GetArgsN(line, 2) // [ list, command ]
	if len(parts) != 2 {
		fmt.Println("missing argument(s)")
		return
	}

	list, command := cf.expandVariables(s, parts[0]), parts[1]

	args := getList(list)
	count := len(args)

	block, _, err := s.Context().ReadBlock(command, "", cf.cmd.ContinuationPrompt)
	if err != nil {
		fmt.Println(err)
		return
	}

	i := 0

	return cf.runLoop(s, block, wait, count, func() bool {
		if i >= count {
			return false
		}

		v := args[i]

		// here we should convert complex types to a meaningful
		// string representation (i.e. json)

		switch t := v.(type) {
		case map[string]interface{}:
			v, _ = simplejson.DumpString(t)

		case []interface{}:
			v, _ = simplejson.DumpString(t)
		}

		s.Context().SetBlockVar("index", i)
		s.Context().SetBlockVar("item", v)
		i++
		return true
	})
}

func (cf *controlFlow) command_load(s *cmd.Session, line string) (stop bool) {
	if len(line) == 0 {
		fmt.Println("missing script file")
		return
	}

	fname := line
	f, err := os.Open(fname)
	if err != nil {
		fmt.Println(err)
		return
	}

	ctx := s.Context()
	prev := ctx.ScanReader(f)
	loops := ctx.Loops
	ctx.Loops = 0
	ctx.Funcs++ // "return" terminates the script

	defer func() {
		ctx.SetScanner(prev)
		ctx.Loops = loops
		ctx.Funcs--
		f.Close()
	}()

	for {
		line, err = s.Context().ReadLine("load", "")
		if err != nil {
			if err != io.EOF {
				fmt.Println(err)
			}
			break
		}

		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			cf.cmd.EmptyLine()
			continue
		}

		// fmt.Println("load-one", line)
		stop = s.OneCmd(line)
		if stop && ctx.Flow == internal.FlowReturn {
			ctx.Flow = internal.FlowNone
			return false
		}
		if stop || cf.cmd.Interrupted() {
			break
		}
	}

	return
}

func (cf *controlFlow) command_sleep(line string) (stop bool) {
	wait := parseWait(line)
	cf.sleepInterrupted(wait)
	return
}

func (cf *controlFlow) command_stop(string) (stop bool) {
	return true
}

func (cf *controlFlow) command_break(s *cmd.Session, line string) (stop bool) {
	if s.Context().Loops == 0 {
		fmt.Println("break outside of a loop")
		return
	}

	s.Context().Flow = internal.FlowBreak
	return true
}

func (cf *controlFlow) command_return(s *cmd.Session, line string) (stop bool) {
	if s.Context().Funcs == 0 {
		fmt.Println("return outside of a function")
		return
	}

	s.Context().Flow = internal.FlowReturn
	return true
}

func (cf *controlFlow) help(line string) (stop bool) {
	if line == "" {
		cf._help(line)

		if names, max := cf.functionNames(); len(names) > 0 {
			fmt.Println()
			fmt.Println("Available functions:")
			fmt.Println("================================================================")

			tp := pretty.NewTabPrinter(80 / (max + 1))
			tp.TabWidth(max + 1)

			for _, c := range names {
				tp.Print(c)
			}
			tp.Println()
		}
	} else if _, ok := cf.getFunction(line); ok {
		fmt.Println(line, "is a function")
	} else {
		cf._help(line)
	}

	return
}

// XXX: don't expand one-line body of "function" or "repeat"
func canExpand(line string) bool {
	if !strings.HasSuffix(line, "{") {
		line = strings.TrimPrefix(line, "go ") // also for a one-line body started with "go"
	}
	if strings.HasPrefix(line, "function ") {
		return false
	}
	if strings.HasPrefix(line, "repeat ") {
		return false
	}
	if strings.HasPrefix(line, "foreach ") {
		return false
	}
	return true
}

func (cf *controlFlow) runFunction(s *cmd.Session, line string) bool {
	if canExpand(line) {
		line = cf.expandVariables(s, line)
	}

	if strings.HasPrefix(line, "@") {
		line = "load " + line[1:]
	} else {
		parts := strings.SplitN(line, " ", 2)

		cname, params := parts[0], ""
		if len(parts) > 1 {
			params = strings.TrimSpace(parts[1])
		}

		if function, ok := cf.getFunction(cname); ok {
			if s.GetBoolVar("echo") {
				fmt.Println(cf.cmd.Prompt, line)
			}

			return s.RunBlock(cname, function, args.GetArgs(params), true)
		}
	}

	return cf._oneCmd(s, line)
}

func (cf *controlFlow) interruptFunction(s os.Signal) bool {
	if s == os.Interrupt && cf.loops.Load() > 0 {
		return false
	}

	return cf._interrupt(s)
}

// PluginInit initialize this plugin
func (cf *controlFlow) PluginInit(c *cmd.Cmd, ctx *internal.Context) error {
	if cf.cmd == c {
		return nil // already initialized
	}
	if cf.cmd != nil { // Plugin is a singleton, but each Cmd needs its own state
		cf = &controlFlow{}
	}

	rand.Seed(time.Now().Unix())

	cf.cmd, cf.ctx = c, ctx
	cf._oneCmd, c.OneCmdSession = c.OneCmdSession, cf.runFunction
	cf._help, c.Help = c.Help, cf.help
	cf._interrupt, c.Interrupt = c.Interrupt, cf.interruptFunction
	cf.functions = make(map[string][]string)

	ctx.AddBlockCommands("function", "if", "foreach", "repeat")

	cf.cmd.AddCompleter("function", cmd.NewWordCompleter(func() (names []string) {
		names, _ = cf.functionNames()
		return
	}, func(s, l string) bool {
		return strings.HasPrefix(l, "function ")
	}))
	cf.cmd.AddCompleter("var", cmd.NewWordCompleter(func() []string {
		return cf.ctx.GetVarNames()
	}, func(s, l string) bool {
		return strings.HasPrefix(l, "var ") || strings.HasPrefix(l, "set ")
	}))

	c.AddSession(cmd.SessionCommand{Name: "function", Help: `function name body`, Call: cf.command_function})
	c.AddSession(cmd.SessionCommand{Name: "var", Help: `var [-g|--global|--parent] [-r|--remove|-u|--unset|-i|-incr|-d|--decr] name value`, Call: cf.command_variable})
	c.AddSession(cmd.SessionCommand{Name: "shift", Help: `shift [n]`, Call: cf.command_shift})
	c.AddSession(cmd.SessionCommand{Name: "if", Help: `if (condition) command`, Call: cf.command_conditional})
	c.AddSession(cmd.SessionCommand{Name: "expr", Help: expr_help, Call: cf.command_expression})
	c.AddSession(cmd.SessionCommand{Name: "foreach", Help: `foreach [--wait=duration] (items...) command`, Call: cf.command_foreach})
	c.AddSession(cmd.SessionCommand{Name: "repeat", Help: `repeat [--count=n] [--wait=duration] [--echo] command`, Call: cf.command_repeat})
	c.AddSession(cmd.SessionCommand{Name: "load", Help: `load script-file`, Call: cf.command_load})
	c.Add(cmd.Command{Name: "sleep", Help: `sleep duration`, Call: cf.command_sleep})
	c.Add(cmd.Command{Name: "stop", Help: `stop function or block`, Call: cf.command_stop})

	c.AddSession(cmd.SessionCommand{Name: "break", Help: `terminate the current loop`, Call: cf.command_break})
	c.AddSession(cmd.SessionCommand{Name: "return", Help: `return from the current function (or script)`, Call: cf.command_return})

	c.Commands["set"] = c.Commands["var"]
	return nil
}
