package internal

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/peterh/liner"
)

type Arguments = map[string]string

type Dict = map[string]interface{}
type List = []interface{}

type Scope int

const (
	InvalidScope Scope = iota
	LocalScope
	ParentScope
	GlobalScope
)

func (s Scope) String() string {
	switch s {
	case LocalScope:
		return "local"
	case ParentScope:
		return "parent"
	case GlobalScope:
		return "global"
	default:
		return "invalid scope"
	}
}

// Flow describes why a command asked to stop.
type Flow int

const (
	FlowNone   Flow = iota // plain "stop": leave the innermost function or loop
	FlowBreak              // leave the innermost loop
	FlowReturn             // leave the current function (or script)
	FlowExit               // terminate the program (or the goroutine)
)

// scope is one level of variables.
//
// Function scopes own the variables that are set while they are active. Block scopes
// (loops) only own the variables explicitly created with SetBlockVar.
type scope struct {
	vars     Arguments
	function bool
}

// shared is the state common to all the contexts created from the same root.
// Its mutex also protects the variables in all scopes.
type shared struct {
	line *liner.State // interactive line reader

	historyFile string
	hasHistory  bool

	blockCommands map[string]bool // commands that can be followed by a { block }

	sync.Mutex
}

// Context is the state of one flow of execution. Each goroutine has its own (see Fork):
// only the global variables and the terminal are shared.
type Context struct {
	*shared

	scanner BasicScanner // current source of lines
	scopes  []*scope     // scopes[0] is the (shared) global scope
	forked  bool

	// These are only accessed by the goroutine that owns the context.
	Flow  Flow // reason for the current stop request
	Loops int  // number of active loops in the current function
	Funcs int  // number of active functions and scripts
}

func NewContext() *Context {
	return &Context{shared: &shared{blockCommands: map[string]bool{}}}
}

// Fork creates the context for a new goroutine, that will read its input from lines.
//
// The new context shares the global variables, gets a copy of all the other variables
// and has its own function scope, so that new variables are private to the goroutine.
func (ctx *Context) Fork(lines []string) *Context {
	ctx.Lock()
	defer ctx.Unlock()

	forked := &Context{shared: ctx.shared, scanner: &ScanLines{lines: lines}, forked: true}

	for i, sc := range ctx.scopes {
		if i > 0 {
			vars := make(Arguments, len(sc.vars))
			for k, v := range sc.vars {
				vars[k] = v
			}
			sc = &scope{vars: vars, function: sc.function}
		}
		forked.scopes = append(forked.scopes, sc)
	}

	forked.scopes = append(forked.scopes, &scope{vars: Arguments{}, function: true})
	return forked
}

// Forked returns true if this context was created by Fork
func (ctx *Context) Forked() bool {
	return ctx.forked
}

// AddBlockCommands registers the commands that can be followed by a { block }
func (ctx *Context) AddBlockCommands(names ...string) {
	ctx.Lock()
	defer ctx.Unlock()

	for _, name := range names {
		ctx.blockCommands[name] = true
	}
}

// StartsBlock returns true if the command line is followed by a { block }
func (ctx *Context) StartsBlock(line string) bool {
	if !strings.HasSuffix(line, "{") {
		return false
	}

	ctx.Lock()
	defer ctx.Unlock()

	name, _, _ := strings.Cut(line, " ")
	return ctx.blockCommands[name]
}

func (ctx *Context) StartLiner(history string) {
	ctx.Lock()
	ctx.line = liner.NewLiner()
	ctx.readHistoryFile(history)
	ctx.Unlock()
	ctx.ScanLiner()
}

func (ctx *Context) StopLiner() {
	ctx.Lock()
	defer ctx.Unlock()

	if ctx.line != nil {
		ctx.writeHistoryFile()
		ctx.line.Close()
	}
}

func (ctx *Context) UpdateHistory(line string) {
	ctx.Lock()
	defer ctx.Unlock()

	if ctx.line != nil {
		ctx.line.AppendHistory(line)
		ctx.hasHistory = true
	}
}

func (ctx *Context) SetWordCompleter(completer func(line string, pos int) (head string, completions []string, tail string)) {
	if ctx.line != nil {
		ctx.line.SetWordCompleter(completer)
	}
}

func (ctx *Context) readHistoryFile(history string) {
	if len(history) == 0 {
		// no history file
		return
	}

	filepath := history // start with current directory
	if f, err := os.Open(filepath); err == nil {
		ctx.line.ReadHistory(f)
		f.Close()

		ctx.historyFile = filepath
		return
	}

	filepath = path.Join(os.Getenv("HOME"), filepath) // then check home directory
	if f, err := os.Open(filepath); err == nil {
		ctx.line.ReadHistory(f)
		f.Close()

		ctx.historyFile = filepath
		return
	}

	if f, err := os.Create(filepath); err == nil { // if we can create the history file, set the path
		// create history file
		f.Close()

		ctx.historyFile = filepath
	}
}

func (ctx *Context) writeHistoryFile() {
	if len(ctx.historyFile) == 0 || !ctx.hasHistory {
		// no history file or no changes
		return
	}

	if f, err := os.Create(ctx.historyFile); err == nil {
		ctx.line.WriteHistory(f)
		f.Close()
	}
}

// PushScope pushes a new function scope for variables, with the associated values
func (ctx *Context) PushScope(vars map[string]string, args []string) {
	values := make(Arguments)

	for k, v := range vars {
		values[k] = v
	}

	if args != nil {
		values["0"] = args[0] // args[0] is the function name
		setArgs(values, args[1:])
	}

	ctx.Lock()
	defer ctx.Unlock()

	ctx.scopes = append(ctx.scopes, &scope{vars: values, function: true})
}

// PushBlockScope pushes a new block scope, for the variables created with SetBlockVar
func (ctx *Context) PushBlockScope() {
	ctx.Lock()
	defer ctx.Unlock()

	ctx.scopes = append(ctx.scopes, &scope{vars: Arguments{}})
}

// PopScope removes the current scope, restoring the previous one
func (ctx *Context) PopScope() {
	ctx.Lock()
	defer ctx.Unlock()

	l := len(ctx.scopes)
	if l == 0 {
		panic("no scopes")
	}

	ctx.scopes = ctx.scopes[:l-1]
}

// functionScope returns the index of the function (or global) scope that contains scope i
func (ctx *Context) functionScope(i int) int {
	for i > 0 && !ctx.scopes[i].function {
		i--
	}

	return i
}

// findScope returns the index of the scope where the variable should be accessed,
// and if the variable is already defined there.
//
// LocalScope is the current function, including its blocks. ParentScope is the caller
// of the current function, including its blocks.
func (ctx *Context) findScope(k string, where Scope) (int, bool) {
	start := len(ctx.scopes) - 1
	if start < 0 {
		panic("no scopes")
	}

	switch where {
	case GlobalScope:
		start = 0

	case ParentScope:
		if start = ctx.functionScope(start); start > 0 {
			start--
		}
	}

	end := ctx.functionScope(start)
	for i := start; i >= end; i-- {
		if _, ok := ctx.scopes[i].vars[k]; ok {
			return i, true
		}
	}

	return end, false
}

// SetVar sets a variable in the current, parent or global scope
func (ctx *Context) SetVar(k string, v interface{}, where Scope) {
	ctx.Lock()
	defer ctx.Unlock()

	i, _ := ctx.findScope(k, where)
	ctx.scopes[i].vars[k] = toString(v)
}

// SetBlockVar sets a variable in the innermost scope, even if this is a block
func (ctx *Context) SetBlockVar(k string, v interface{}) {
	ctx.Lock()
	defer ctx.Unlock()

	ctx.scopes[len(ctx.scopes)-1].vars[k] = toString(v)
}

// UnsetVar removes a variable from the current, parent or global scope.
// It returns false if the variable is not defined there.
func (ctx *Context) UnsetVar(k string, where Scope) bool {
	ctx.Lock()
	defer ctx.Unlock()

	i, ok := ctx.findScope(k, where)
	delete(ctx.scopes[i].vars, k)
	return ok
}

// GetVar return the value of the specified variable from the closest scope
func (ctx *Context) GetVar(k string) (string, bool) {
	ctx.Lock()
	defer ctx.Unlock()

	return ctx.getVar(k)
}

// UpdateVar allows to atomically change the value of a variable. The `update` callback receives the
// current value and should returns the new value.
//
// If the variable is not defined in the current function, LocalScope starts from the visible value
// (as "set name $name" would do). The other scopes start from an empty value.
func (ctx *Context) UpdateVar(k string, where Scope, update func(string) interface{}) string {
	ctx.Lock()
	defer ctx.Unlock()

	i, ok := ctx.findScope(k, where)
	current := ctx.scopes[i].vars[k]
	if !ok && where != GlobalScope && where != ParentScope {
		current, _ = ctx.getVar(k)
	}

	v := toString(update(current))
	ctx.scopes[i].vars[k] = v
	return v
}

// getVar return the value of the specified variable from the closest scope
func (ctx *Context) getVar(k string) (string, bool) {
	positional := isPositional(k)

	for i := len(ctx.scopes) - 1; i >= 0; i-- {
		vars := ctx.scopes[i].vars
		if v, ok := vars[k]; ok {
			return v, true
		}
		if _, ok := vars["#"]; ok && positional {
			break // don't return the arguments of the caller
		}
	}

	return "", false
}

// isPositional returns true for the names of function arguments: *, #, 0, 1...
func isPositional(k string) bool {
	return k == "*" || k == "#" || (k != "" && strings.Trim(k, "0123456789") == "")
}

func toString(v interface{}) string {
	return fmt.Sprintf("%v", v)
}

// GetAllVars return a copy of all variables available at the current scope
func (ctx *Context) GetAllVars() (all Arguments) {
	ctx.Lock()
	defer ctx.Unlock()

	all = Arguments{}

	for _, sc := range ctx.scopes {
		if _, ok := sc.vars["#"]; ok { // hide the arguments of the caller
			for k := range all {
				if isPositional(k) {
					delete(all, k)
				}
			}
		}

		for k, v := range sc.vars {
			all[k] = v
		}
	}

	return
}

// GetVarNames return the sorted names of all variables available at the current scope
func (ctx *Context) GetVarNames() (names []string) {
	for name := range ctx.GetAllVars() {
		names = append(names, name)
	}

	sort.Strings(names)
	return
}

// setArgs sets the function arguments: 1, 2..., * and #
func setArgs(vars Arguments, args []string) {
	for i, v := range args {
		vars[strconv.Itoa(i+1)] = v
	}

	vars["*"] = strings.Join(args, " ") // all args
	vars["#"] = strconv.Itoa(len(args))
}

// ShiftArgs removes the first n arguments of the current function
func (ctx *Context) ShiftArgs(n int) {
	ctx.Lock()
	defer ctx.Unlock()

	for i := len(ctx.scopes) - 1; i >= 0; i-- {
		vars := ctx.scopes[i].vars
		count, ok := vars["#"]
		if !ok {
			continue
		}

		nargs, _ := strconv.Atoi(count)
		if n < 0 || n > nargs {
			return // don't touch arguments
		}

		var args []string
		for i := 1; i <= nargs; i++ {
			k := strconv.Itoa(i)
			if i > n {
				args = append(args, vars[k])
			}
			delete(vars, k)
		}

		setArgs(vars, args)
		return
	}
}

// A basic scanner interface
type BasicScanner interface {
	Scan(prompt string) bool
	Text() string
	Err() error
}

// An implementation of basicScanner that works on a list of lines
type ScanLines struct {
	lines []string
}

func (s *ScanLines) Scan(prompt string) bool {
	return len(s.lines) > 0
}

func (s *ScanLines) Text() (text string) {
	if len(s.lines) == 0 {
		return
	}

	text, s.lines = s.lines[0], s.lines[1:]
	return
}

func (s *ScanLines) Err() (err error) {
	return
}

// An implementation of basicScanner that works with "liner"
type ScanLiner struct {
	line *liner.State
	text string
	err  error
}

func (s *ScanLiner) Scan(prompt string) bool {
	s.text, s.err = s.line.Prompt(prompt)
	return s.err == nil
}

func (s *ScanLiner) Text() string {
	return s.text
}

func (s *ScanLiner) Err() error {
	return s.err
}

// An implementation of basicScanner that works with an io.Reader (wrapped in a bufio.Scanner)
type ScanReader struct {
	sr *bufio.Scanner
}

func (s *ScanReader) Scan(prompt string) bool {
	return s.sr.Scan()
}

func (s *ScanReader) Text() string {
	return s.sr.Text()
}

func (s *ScanReader) Err() error {
	return s.sr.Err()
}

// SetScanner sets the current scanner and return the previos one
func (ctx *Context) SetScanner(curr BasicScanner) (prev BasicScanner) {
	ctx.Lock()
	defer ctx.Unlock()

	prev, ctx.scanner = ctx.scanner, curr
	return
}

// ScanLiner sets the current scanner to a "liner" scanner
func (ctx *Context) ScanLiner() BasicScanner {
	return ctx.SetScanner(&ScanLiner{line: ctx.line})
}

// ScanBlock sets the current scanner to a block scanner
func (ctx *Context) ScanBlock(block []string) BasicScanner {
	return ctx.SetScanner(&ScanLines{lines: block})
}

// ScanReader sets the current scanner to an io.Reader scanner
func (ctx *Context) ScanReader(r io.Reader) BasicScanner {
	return ctx.SetScanner(&ScanReader{sr: bufio.NewScanner(r)})
}

func (ctx *Context) readOneLine(prompt string) (line string, err error) {
	ctx.Lock()
	scanner := ctx.scanner
	ctx.Unlock()

	if scanner == nil {
		panic("nil scanner")
	}

	if scanner.Scan(prompt) {
		line = scanner.Text()
	} else if scanner.Err() != nil {
		err = scanner.Err()
	} else {
		err = io.EOF
	}

	// fmt.Printf("readOneLine:%v %q %v\n", prompt, line, err)
	return
}

func (ctx *Context) ReadLine(prompt, cont string) (line string, err error) {
	line, err = ctx.readOneLine(prompt)
	if err != nil {
		return
	}

	line = strings.TrimSpace(line)

	//
	// merge lines ending with '\' into one single line
	//
	for strings.HasSuffix(line, "\\") { // continuation
		line = strings.TrimRight(line, "\\")
		line = strings.TrimSpace(line)

		l, err := ctx.readOneLine(cont)
		if err != nil {
			fmt.Fprintln(os.Stderr, "continuation", err)
			break
		}

		line += " " + strings.TrimSpace(l)
	}

	return
}

func (ctx *Context) ReadBlock(body, next, cont string) ([]string, []string, error) {
	if !strings.HasSuffix(body, "{") { // one line body
		body := strings.Replace(body, "\\$", "$", -1) // for one-liners variables should be escaped
		return []string{body}, nil, nil
	}

	if body != "{" { // we can't do inline command + body
		return nil, nil, fmt.Errorf("unexpected body and block")
	}

	block1, line, err := ctx.readBody(cont)
	if err != nil {
		return nil, nil, err
	}

	line = strings.TrimPrefix(line, "}")
	line = strings.TrimSpace(line)

	if isComment(line) {
		return block1, nil, nil
	}

	if next != "" && !strings.HasPrefix(line, next) {
		return nil, nil, fmt.Errorf("expected %q, got %q", next, line)
	}

	line = line[len(next):]
	line = strings.TrimSpace(line)

	if line != "{" {
		return nil, nil, fmt.Errorf("expected {, got %q", line)
	}

	block2, _, err := ctx.readBody(cont)
	if err != nil {
		return nil, nil, err
	}

	return block1, block2, nil
}

// isComment returns true if the line is empty or a comment
func isComment(line string) bool {
	return line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//")
}

// readBody reads the body of a block, after the opening bracket.
// It returns the lines in the block and the line with the closing bracket.
func (ctx *Context) readBody(cont string) (body []string, last string, err error) {
	opened := 1

	for {
		line, err := ctx.ReadLine(cont, cont)
		if err != nil {
			return nil, "", err
		}

		if !isComment(line) {
			if strings.HasPrefix(line, "}") {
				opened -= 1
				if opened <= 0 {
					return body, line, nil
				}
			}
			if strings.HasSuffix(line, "{") {
				opened += 1
			}
		}

		body = append(body, line)
	}
}

// ReadRawBlocks reads all the lines that belong to a block command, after the
// opening bracket and including the closing one (and the "else" block, if there is one).
func (ctx *Context) ReadRawBlocks(cont string) (lines []string, err error) {
	for {
		body, last, err := ctx.readBody(cont)
		if err != nil {
			return nil, err
		}

		lines = append(append(lines, body...), last)
		if !strings.HasSuffix(last, "{") {
			return lines, nil
		}
	}
}

func (ctx *Context) ResetTerminal() {
	if ctx.line != nil {
		ctx.line.Close()
	}
}

func (ctx *Context) TerminalMode() (liner.ModeApplier, error) {
	return liner.TerminalMode()
}

func (ctx *Context) RestoreMode(m liner.ModeApplier) {
	if m != nil {
		m.ApplyMode()
	}
}
