package cmd

import (
	"strconv"

	"github.com/gobs/cmd/internal"
)

// Session is the state of one flow of execution: the command loop has one, and each
// command started with "go" gets its own.
//
// Sessions share the global variables, but local variables, function arguments and the
// lines being executed are private to the session.
type Session struct {
	cmd    *Cmd
	ctx    *internal.Context
	locals map[local]any // see NewLocal
}

// SessionCommand describes a command that receives the Session it's running in.
//
// Commands that read or write variables should use this (see Cmd.AddSession) in order to
// work correctly when executed via "go". A regular Command can only use the methods in Cmd,
// that always operate on the variables of the main session.
type SessionCommand struct {
	// command name
	Name string
	// command description
	Help string
	// the function to call to execute the command
	Call func(*Session, string) bool
	// the function to call to print the help string
	HelpFunc func()
}

// AddSession adds a session-aware command to the command interpreter.
// Overrides a command with the same name, if there was one
func (cmd *Cmd) AddSession(command SessionCommand) {
	cmd.Add(Command{
		Name:     command.Name,
		Help:     command.Help,
		Call:     func(line string) bool { return command.Call(cmd.main, line) },
		HelpFunc: command.HelpFunc,
	})

	cmd.sessionCalls[command.Name] = command.Call
}

// Cmd returns the command interpreter for this session
func (s *Session) Cmd() *Cmd {
	return s.cmd
}

// Context is only for the plugins in this module. It shouldn't be used by end-user applications.
func (s *Session) Context() *internal.Context {
	return s.ctx
}

// Main returns true for the session of the command loop, and false for the ones started with "go"
func (s *Session) Main() bool {
	return s == s.cmd.main
}

// fork creates a new session for a goroutine, that will execute the specified lines
func (s *Session) fork(lines []string) *Session {
	child := &Session{cmd: s.cmd, ctx: s.ctx.Fork(lines), locals: make(map[local]any, len(s.locals))}
	for l, v := range s.locals {
		child.locals[l] = l.forkValue(v)
	}

	return child
}

// OneCmd executes one command in this session
func (s *Session) OneCmd(line string) (stop bool) {
	s.ctx.Flow = internal.FlowNone

	if s == s.cmd.main {
		stop = s.cmd.OneCmd(line)
	} else {
		stop = s.cmd.OneCmdSession(s, line)
	}

	if !stop {
		s.ctx.Flow = internal.FlowNone
	}
	return
}

// RunBlock runs a block of code.
//
// If name is not empty the block is the body of a function: it gets its own scope and arguments,
// and stopping it doesn't stop the caller (unless the program should terminate).
//
// Note: this is public because it's needed by the ControlFlow plugin (and can't be in internal
// because of circular dependencies). It shouldn't be used by end-user applications.
func (s *Session) RunBlock(name string, body []string, args []string, newscope bool) (stop bool) {
	ctx := s.ctx
	function := name != ""

	prev := ctx.ScanBlock(body)
	defer ctx.SetScanner(prev)

	if newscope {
		if function {
			ctx.PushScope(nil, append([]string{name}, args...))
		} else {
			ctx.PushBlockScope()
		}
		defer ctx.PopScope()
	}

	if function {
		loops := ctx.Loops
		ctx.Loops = 0
		ctx.Funcs++

		defer func() {
			ctx.Loops = loops
			ctx.Funcs--
		}()
	}

	stop = s.runLoop(false)

	if function && ctx.Flow != internal.FlowExit {
		ctx.Flow = internal.FlowNone
		stop = false
	}

	return
}

// SetVar sets a variable in the current function (or a global variable, outside of functions)
func (s *Session) SetVar(k string, v interface{}) {
	s.ctx.SetVar(k, v, internal.LocalScope)
}

// UpdateVar allows to atomically change the value of a variable. The `update` callback receives the
// current value and should returns the new value.
func (s *Session) UpdateVar(k string, update func(string) interface{}) string {
	return s.ctx.UpdateVar(k, internal.LocalScope, update)
}

// UnsetVar removes a variable from the current function
func (s *Session) UnsetVar(k string) {
	s.ctx.UnsetVar(k, internal.LocalScope)
}

// ChangeVar sets a variable in the current function
// and calls the OnChange method
func (s *Session) ChangeVar(k string, v interface{}) {
	var oldv interface{} = NoVar
	if cur, ok := s.ctx.GetVar(k); ok {
		oldv = cur
	}
	if newv := s.cmd.OnChange(k, oldv, v); newv == NoVar {
		s.UnsetVar(k)
	} else {
		s.SetVar(k, newv)
	}
}

// GetVar return the value of the specified variable from the closest scope
func (s *Session) GetVar(k string) (string, bool) {
	return s.ctx.GetVar(k)
}

// GetBoolVar returns the value of the variable as boolean
func (s *Session) GetBoolVar(name string) (val bool) {
	sval, _ := s.ctx.GetVar(name)
	val, _ = strconv.ParseBool(sval)
	return
}

// GetIntVar returns the value of the variable as int
func (s *Session) GetIntVar(name string) (val int) {
	sval, _ := s.ctx.GetVar(name)
	val, _ = strconv.Atoi(sval)
	return
}

// SilentResult returns true if the command should be silent
// (not print results to the console, but only store in return variable)
func (s *Session) SilentResult() bool {
	return !s.GetBoolVar("print")
}
