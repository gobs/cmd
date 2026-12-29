/*
	 This package is used to implement a "line oriented command interpreter", inspired by the python package with
	 the same name http://docs.python.org/2/library/cmd.html

	 Usage:

		 commander := &Cmd{...}
		 commander.Init()

		 commander.Add(Command{...})
		 commander.Add(Command{...})

		 commander.CmdLoop()
*/
package cmd

import (
	"github.com/alitto/pond"
	"github.com/gobs/args"
	"github.com/gobs/cmd/internal"
	"github.com/gobs/pretty"
	"github.com/peterh/liner"
	"golang.org/x/sync/errgroup"

	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	// NoVar is passed to Command.OnChange to indicate that the variable is not set or needs to be deleted
	NoVar = &struct{}{}
)

// This is used to describe a new command
type Command struct {
	// command name
	Name string
	// command description
	Help string
	// the function to call to execute the command
	Call func(string) bool
	// the function to call to print the help string
	HelpFunc func()
}

func (c *Command) DefaultHelp() {
	if len(c.Help) > 0 {
		fmt.Println(c.Help)
	} else {
		fmt.Println("No help for ", c.Name)
	}
}

type Completer interface {
	Complete(string, string) []string // Complete(start, full-line) returns matches
}

type linkedCompleter struct {
	name      string
	completer Completer
	next      *linkedCompleter
}

type CompleterWords func() []string
type CompleterCond func(start, line string) bool

// The context for command completion
type WordCompleter struct {
	// a function that returns the list of words to match on
	Words CompleterWords
	// a function that returns true if this completer should be executed
	Cond CompleterCond
}

func (c *WordCompleter) Complete(start, line string) (matches []string) {
	if c.Cond != nil && c.Cond(start, line) == false {
		return
	}

	for _, w := range c.Words() {
		if strings.HasPrefix(w, start) {
			matches = append(matches, w)
		}
	}

	return
}

// Create a WordCompleter and initialize with list of words
func NewWordCompleter(words CompleterWords, cond CompleterCond) *WordCompleter {
	return &WordCompleter{Words: words, Cond: cond}
}

//
// A "context" for the "go" command
//

type GoRunner interface {
	Run(task func())
	Wait()
}

// tryRunner is implemented by the runners that can refuse a task instead of blocking.
//
// It's needed to run a "go" command inside another one: waiting for a free worker
// would deadlock if all the workers are doing the same.
type tryRunner interface {
	TryRun(task func()) bool
}

// This is a runner where you can wait for completions of all tasks
// with the option to specify the maximum number of tasks to run in parallel.
type groupRunner struct {
	waitGroup errgroup.Group
}

func GroupRunner(workers int) GoRunner {
	b := &groupRunner{}
	if workers > 0 { // a limit of 0 would block forever
		b.waitGroup.SetLimit(workers)
	}

	return b
}

func (r *groupRunner) Run(task func()) {
	r.waitGroup.Go(func() error {
		task()
		return nil
	})
}

func (r *groupRunner) TryRun(task func()) bool {
	return r.waitGroup.TryGo(func() error {
		task()
		return nil
	})
}

func (r *groupRunner) Wait() {
	// log.Println("wait")
	r.waitGroup.Wait()
}

//
// This is a runner based on a goroutine pool.
//

type pooled struct {
	pool  *pond.WorkerPool
	tasks sync.WaitGroup
}

func PoolRunner(workers, capacity int, options ...pond.Option) GoRunner {
	return &pooled{pool: pond.New(workers, capacity, options...)}
}

func (r *pooled) Run(task func()) {
	r.tasks.Add(1)
	r.pool.Submit(func() {
		defer r.tasks.Done()
		task()
	})
}

func (r *pooled) TryRun(task func()) bool {
	r.tasks.Add(1)
	ok := r.pool.TrySubmit(func() {
		defer r.tasks.Done()
		task()
	})
	if !ok {
		r.tasks.Done()
	}
	return ok
}

func (r *pooled) Wait() {
	r.tasks.Wait() // running tasks can still submit new ones, so don't stop the pool yet
	r.pool.StopAndWait()
}

// This the the "context" for the command interpreter
type Cmd struct {
	// the prompt string
	Prompt string

	// the continuation prompt string
	ContinuationPrompt string

	// the history file
	HistoryFile string

	// this function is called to fetch the current prompt
	// so it can be overridden to provide a dynamic prompt
	GetPrompt func(bool) string

	// this function is called before starting the command loop
	PreLoop func()

	// this function is called before terminating the command loop
	PostLoop func()

	// this function is called before executing the selected command
	PreCmd func(string)

	// this function is called after a command has been executed
	// return true to terminate the interpreter, false to continue
	PostCmd func(string, bool) bool

	// this function is called to execute one command
	OneCmd func(string) bool

	// this function is called to execute one command in a specific session.
	// The default OneCmd calls this for the main session. Commands started with "go"
	// are executed by calling this directly.
	OneCmdSession func(*Session, string) bool

	// this function is called if the last typed command was an empty line
	EmptyLine func()

	// this function is called if the command line doesn't match any existing command
	// by default it displays an error message
	Default func(string)

	// this function is called when the user types the "help" command.
	// It is implemented so that it can be overwritten, mainly to support plugins.
	Help func(string) bool

	// this function is called to implement command completion.
	// it should return a list of words that match the input text
	Complete func(string, string) []string

	// this function is called when a variable change (via set/var command).
	// it should return the new value to set the variable to (to force type casting)
	//
	// oldv will be nil if a new varabile is being created
	//
	// newv will be nil if the variable is being deleted
	OnChange func(name string, oldv, newv interface{}) interface{}

	// this function is called when the user tries to interrupt a running
	// command. If it returns true, the application will be terminated.
	Interrupt func(os.Signal) bool

	// this function is called when recovering from a panic.
	// If it returns true, the application will be terminated.
	Recover func(interface{}) bool

	// if true, enable shell commands
	EnableShell bool

	// if true, print elapsed time
	Timing bool

	// if true, print command before executing
	Echo bool

	// if true, don't print result of some operations (stored in result variables)
	Silent bool

	// if true, a Ctrl-C should return an error
	// CtrlCAborts bool

	// this is the list of available commands indexed by command name
	Commands map[string]Command

	///////// private stuff /////////////
	completers *linkedCompleter

	commandNames      []string
	commandCompleter  *WordCompleter
	functionCompleter *WordCompleter

	runner GoRunner

	interrupted  bool
	main         *Session          // the session for the command loop
	context      *internal.Context // same as main.ctx
	sessionCalls map[string]func(*Session, string) bool
	stdout       *os.File // original stdout
	sync.RWMutex
}

// Initialize the command interpreter context
func (cmd *Cmd) Init(plugins ...Plugin) {
	if cmd.GetPrompt == nil {
		cmd.GetPrompt = func(cont bool) string {
			if cont {
				return cmd.ContinuationPrompt
			}

			return cmd.Prompt
		}
	}
	if cmd.PreLoop == nil {
		cmd.PreLoop = func() {}
	}
	if cmd.PostLoop == nil {
		cmd.PostLoop = func() {}
	}
	if cmd.PreCmd == nil {
		cmd.PreCmd = func(string) {}
	}
	if cmd.PostCmd == nil {
		cmd.PostCmd = func(line string, stop bool) bool { return stop }
	}
	if cmd.OneCmdSession == nil {
		if oneCmd := cmd.OneCmd; oneCmd != nil { // overridden by the application
			cmd.OneCmdSession = func(_ *Session, line string) bool { return oneCmd(line) }
		} else {
			cmd.OneCmdSession = cmd.oneCmd
		}
		cmd.OneCmd = func(line string) bool { return cmd.OneCmdSession(cmd.main, line) }
	}
	if cmd.EmptyLine == nil {
		cmd.EmptyLine = func() {}
	}
	if cmd.Default == nil {
		cmd.Default = func(line string) { fmt.Printf("invalid command: %v\n", line) }
	}
	if cmd.OnChange == nil {
		cmd.OnChange = func(name string, oldv, newv interface{}) interface{} { return newv }
	}
	if cmd.Interrupt == nil {
		cmd.Interrupt = func(sig os.Signal) bool { return true }
	}
	if cmd.Recover == nil {
		cmd.Recover = func(r interface{}) bool { return true }
	}
	if cmd.Help == nil {
		cmd.Help = cmd.help
	}
	cmd.context = internal.NewContext()
	cmd.context.PushScope(nil, nil)
	cmd.main = &Session{cmd: cmd, ctx: cmd.context}

	cmd.stdout = os.Stdout

	cmd.Commands = make(map[string]Command)
	cmd.sessionCalls = make(map[string]func(*Session, string) bool)
	cmd.Add(Command{Name: "help", Help: `list available commands`, Call: func(line string) bool {
		return cmd.Help(line)
	}})
	cmd.Add(Command{Name: "echo", Help: `echo input line`, Call: cmd.command_echo})
	cmd.AddSession(SessionCommand{Name: "go",
		Help: `go cmd: asynchronous execution of cmd, or 'go [--start [n]|--pool [w [cap]]|--wait]'`,
		Call: cmd.command_go})
	cmd.AddSession(SessionCommand{Name: "time", Help: `time [starttime]`, Call: cmd.command_time})
	cmd.Add(Command{Name: "output", Help: `output [filename|--]`, Call: cmd.command_output})
	cmd.AddSession(SessionCommand{Name: "exit", Help: `exit program (or terminate the current "go" command)`, Call: cmd.command_exit})

	for _, p := range plugins {
		if err := p.PluginInit(cmd, cmd.context); err != nil {
			panic("plugin initialization failed: " + err.Error())
		}
	}

	cmd.SetVar("echo", cmd.Echo)
	cmd.SetVar("print", !cmd.Silent)
	cmd.SetVar("timing", cmd.Timing)
}

func (cmd *Cmd) setInterrupted(interrupted bool) {
	cmd.Lock()
	cmd.interrupted = interrupted
	cmd.Unlock()
}

func (cmd *Cmd) Interrupted() (interrupted bool) {
	cmd.RLock()
	interrupted = cmd.interrupted
	cmd.RUnlock()
	return
}

// Plugin is the interface implemented by plugins
type Plugin interface {
	PluginInit(cmd *Cmd, ctx *internal.Context) error
}

func (cmd *Cmd) SetPrompt(prompt string, max int) {
	l := len(prompt)

	if max > 3 && l > max {
		max -= 3 // for "..."
		prompt = "..." + prompt[l-max:]
	}

	cmd.Prompt = prompt
}

// Update function completer (when function list changes)
func (cmd *Cmd) updateCompleters() {
	if c := cmd.GetCompleter(""); c == nil { // default completer
		cmd.commandNames = make([]string, 0, len(cmd.Commands))
		for name := range cmd.Commands {
			cmd.commandNames = append(cmd.commandNames, name)
		}
		sort.Strings(cmd.commandNames) // for help listing

		cmd.AddCompleter("", NewWordCompleter(func() []string {
			return cmd.commandNames
		}, func(s, l string) bool {
			return s == l // check if we are at the beginning of the line
		}))

		cmd.AddCompleter("help", NewWordCompleter(func() []string {
			return cmd.commandNames
		}, func(s, l string) bool {
			return strings.HasPrefix(l, "help ")
		}))
	}
}

func (cmd *Cmd) wordCompleter(line string, pos int) (head string, completions []string, tail string) {
	start := strings.LastIndex(line[:pos], " ")

	for c := cmd.completers; c != nil; c = c.next {
		if completions = c.completer.Complete(line[start+1:], line); completions != nil {
			return line[:start+1], completions, line[pos:]
		}
	}

	if cmd.Complete != nil {
		return line[:start+1], cmd.Complete(line[start+1:], line), line[pos:]
	}

	return
}

func (cmd *Cmd) AddCompleter(name string, c Completer) {
	lc := &linkedCompleter{name: name, completer: c, next: cmd.completers}
	cmd.completers = lc
}

func (cmd *Cmd) GetCompleter(name string) Completer {
	for c := cmd.completers; c != nil; c = c.next {
		if c.name == name {
			return c.completer
		}
	}

	return nil
}

// execute shell command
func shellExec(command string) {
	args := args.GetArgs(command)
	if len(args) < 1 {
		fmt.Println("No command to exec")
	} else {
		if strings.ContainsAny(command, "$*~") {
			if _, err := exec.LookPath("sh"); err == nil {
				args = []string{"sh", "-c", command}
			}
		}
		cmd := exec.Command(args[0])
		cmd.Args = args
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		if err := cmd.Run(); err != nil {
			fmt.Println(err)
		}
	}
}

// execute shell command and pipe input and/or output
func pipeExec(command string) *os.File {
	args := args.GetArgs(command)
	if len(args) < 1 {
		fmt.Println("No command to exec")
	} else {
		if strings.ContainsAny(command, "$*~") {
			if _, err := exec.LookPath("sh"); err == nil {
				args = []string{"sh", "-c", command}
			}
		}
		cmd := exec.Command(args[0])
		cmd.Args = args
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		pr, pw, err := os.Pipe()
		if err != nil {
			fmt.Println("cannot create pipe:", err)
			return nil
		}

		cmd.Stdin = pr

		go func() {
			if err := cmd.Run(); err != nil {
				fmt.Println(err)
			}
		}()

		return pw
	}

	return nil
}

// Add a command to the command interpreter.
// Overrides a command with the same name, if there was one
func (cmd *Cmd) Add(command Command) {
	if command.HelpFunc == nil {
		command.HelpFunc = command.DefaultHelp
	}

	cmd.Commands[command.Name] = command
	delete(cmd.sessionCalls, command.Name) // see AddSession
}

// Default help command.
// It lists all available commands or it displays the help for the specified command
func (cmd *Cmd) help(line string) (stop bool) {
	fmt.Println("")

	if line == "--all" {
		fmt.Println("Available commands (use 'help <topic>'):")
		fmt.Println("================================================================")
		for _, c := range cmd.commandNames {
			fmt.Printf("%v: ", c)
			cmd.Commands[c].HelpFunc()
		}
	} else if len(line) == 0 {
		fmt.Println("Available commands (use 'help <topic>'):")
		fmt.Println("================================================================")

		max := 0

		for _, c := range cmd.commandNames {
			if len(c) > max {
				max = len(c)
			}
		}

		tp := pretty.NewTabPrinter(80 / (max + 1))
		tp.TabWidth(max + 1)

		for _, c := range cmd.commandNames {
			tp.Print(c)
		}
		tp.Println()
	} else if c, ok := cmd.Commands[line]; ok {
		c.HelpFunc()
	} else {
		fmt.Println("unknown command or function")
	}

	fmt.Println("")
	return
}

func (cmd *Cmd) command_echo(line string) (stop bool) {
	if strings.HasPrefix(line, "-n ") {
		fmt.Print(strings.TrimSpace(line[3:]))
	} else {
		fmt.Println(line)
	}
	return
}

// parseWorkers returns the first non empty value as a positive number
func parseWorkers(def int, values ...string) (int, error) {
	for _, v := range values {
		if v == "" {
			continue
		}

		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("expected a positive number, got %q", v)
		}
		return n, nil
	}

	return def, nil
}

func (cmd *Cmd) getRunner() GoRunner {
	cmd.RLock()
	defer cmd.RUnlock()
	return cmd.runner
}

func (cmd *Cmd) setRunner(r GoRunner) {
	cmd.Lock()
	defer cmd.Unlock()
	cmd.runner = r
}

func (cmd *Cmd) command_go(s *Session, line string) (stop bool) {
	if strings.HasPrefix(line, "-") {
		// should be --start, --pool or --wait

		if s.ctx.Forked() {
			fmt.Println("go options can't be used inside a go command")
			return
		}

		args := args.ParseArgs(line)

		arg := func(i int) string {
			if i < len(args.Arguments) {
				return args.Arguments[i]
			}
			return ""
		}

		if v, ok := args.Options["start"]; ok {
			max, err := parseWorkers(-1, arg(0), v)
			if err != nil {
				fmt.Println(err)
				return
			}

			fmt.Println("start with", max, "workers")
			cmd.setRunner(GroupRunner(max))
		} else if v, ok := args.Options["pool"]; ok {
			pmax, err := parseWorkers(1, arg(0), v)
			if err != nil {
				fmt.Println(err)
				return
			}

			pcap := 10
			if pcap < pmax {
				pcap = pmax
			}
			if pcap, err = parseWorkers(pcap, arg(1)); err != nil {
				fmt.Println(err)
				return
			}

			fmt.Println("pool with", pmax, "workers", pcap, "capacity")
			cmd.setRunner(PoolRunner(pmax, pcap, pond.PanicHandler(func(p any) {
				panic(p)
			})))
		} else if _, ok := args.Options["wait"]; ok {
			if runner := cmd.getRunner(); runner == nil {
				fmt.Println("error: go --wait without a previous go --start or go --pool")
			} else {
				runner.Wait()
				cmd.setRunner(nil)
			}
		} else {
			fmt.Println("invalid option")
		}

		return
	}

	if strings.HasPrefix(line, "go ") {
		fmt.Println("Don't go go me!")
		return
	}

	// The goroutine can't share the input with this session,
	// so if there is a block it needs to be read now.
	var block []string

	if s.ctx.StartsBlock(line) {
		var err error

		if block, err = s.ctx.ReadRawBlocks(cmd.ContinuationPrompt); err != nil {
			fmt.Println(err)
			return
		}
	}

	// This also needs to be done now, to get the current value of the variables
	child := s.fork(block)

	runner := cmd.getRunner()
	if runner == nil {
		go child.OneCmd(line)
		return
	}

	task := func() {
		// fmt.Println("RUN", line)
		child.OneCmd(line)
	}

	if try, ok := runner.(tryRunner); ok && s.ctx.Forked() {
		if !try.TryRun(task) {
			task() // no workers available: use the current one
		}
	} else {
		runner.Run(task)
	}

	return
}

func (cmd *Cmd) command_time(s *Session, line string) (stop bool) {
	if line == "-m" || line == "--milli" || line == "--millis" {
		t := time.Now().UnixNano() / int64(time.Millisecond)
		if !s.SilentResult() {
			fmt.Println(t)
		}

		s.SetVar("time", t)
	} else if line == "" {
		t := time.Now().Format(time.RFC3339)
		if !s.SilentResult() {
			fmt.Println(t)
		}

		s.SetVar("time", t)
	} else {
		if t, err := time.Parse(time.RFC3339, line); err != nil {
			fmt.Println("invalid start time")
		} else {
			d := time.Since(t).Round(time.Millisecond)
			if !s.SilentResult() {
				fmt.Println(d)
			}
			s.SetVar("elapsed", d.Seconds())
		}
	}

	return
}

func (cmd *Cmd) command_output(line string) (stop bool) {
	if line != "" {
		if line == "--" {
			if cmd.stdout != nil && os.Stdout != cmd.stdout { // default stdout
				os.Stdout.Close()
				os.Stdout = cmd.stdout
			}
		} else if strings.HasPrefix(line, "|") { // pipe
			line = strings.TrimSpace(line[1:])

			w := pipeExec(line)
			if w == nil {
				return
			}

			if cmd.stdout == nil {
				cmd.stdout = os.Stdout
			} else if cmd.stdout != os.Stdout {
				os.Stdout.Close()
			}

			os.Stdout = w
		} else {
			f, err := os.Create(line)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return
			}

			if cmd.stdout == nil {
				cmd.stdout = os.Stdout
			} else if cmd.stdout != os.Stdout {
				os.Stdout.Close()
			}

			os.Stdout = f
		}
	}

	fmt.Fprintln(os.Stderr, "output:", os.Stdout.Name())
	return
}

func (cmd *Cmd) command_exit(s *Session, line string) (stop bool) {
	if !s.SilentResult() && !s.ctx.Forked() {
		fmt.Println("goodbye!")
	}

	s.ctx.Flow = internal.FlowExit
	return true
}

// This method executes one command
func (cmd *Cmd) oneCmd(s *Session, line string) (stop bool) {
	defer func() {
		if r := recover(); r != nil {
			/*
			   if !s.SilentResult() {
			       fmt.Println("recovered:", r)
			   }
			*/

			if stop = cmd.Recover(r); stop {
				s.ctx.Flow = internal.FlowExit
			}
		}
	}()

	if s.GetBoolVar("timing") {
		start := time.Now()
		defer func() {
			d := time.Since(start).Truncate(time.Millisecond)
			s.SetVar("elapsed", d.Seconds())

			if !s.SilentResult() {
				fmt.Println("Elapsed:", d)
			}
		}()
	}

	if s.GetBoolVar("echo") {
		fmt.Println(cmd.GetPrompt(false), line)
	}

	if cmd.EnableShell && strings.HasPrefix(line, "!") {
		shellExec(line[1:])
		return
	}

	var cname, params string

	parts := strings.SplitN(line, " ", 2)

	cname = parts[0]
	if len(parts) > 1 {
		params = strings.TrimSpace(parts[1])
	}

	if command, ok := cmd.Commands[cname]; ok {
		// use command.Name, because cname could be an alias
		if call, ok := cmd.sessionCalls[command.Name]; ok {
			stop = call(s, params)
		} else {
			stop = command.Call(params)
		}
	} else {
		cmd.Default(line)
	}

	return
}

// This is the command interpreter entry point.
// It displays a prompt, waits for a command and executes it until the selected command returns true
func (cmd *Cmd) CmdLoop() {
	if len(cmd.Prompt) == 0 {
		cmd.Prompt = "> "
	}
	if len(cmd.ContinuationPrompt) == 0 {
		cmd.ContinuationPrompt = ": "
	}

	cmd.context.StartLiner(cmd.HistoryFile)
	cmd.context.SetWordCompleter(cmd.wordCompleter)

	cmd.updateCompleters()
	cmd.PreLoop()

	defer func() {
		cmd.context.StopLiner()
		cmd.PostLoop()

		if os.Stdout != cmd.stdout {
			os.Stdout.Close()
			os.Stdout = cmd.stdout
		}
	}()

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)

	go func() {
		for sig := range sigc {
			cmd.setInterrupted(true)
			cmd.context.ResetTerminal()

			if cmd.Interrupt(sig) {
				// rethrow signal to kill app
				signal.Stop(sigc)
				p, _ := os.FindProcess(os.Getpid())
				p.Signal(sig)
			} else {
				//signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
			}
		}
	}()

	cmd.main.runLoop(true)
}

func (s *Session) runLoop(mainLoop bool) (stop bool) {
	cmd := s.cmd

	// loop until ReadLine returns nil (signalling EOF)
	for {
		line, err := s.ctx.ReadLine(cmd.GetPrompt(false), cmd.GetPrompt(true))
		if err != nil {
			if err != io.EOF {
				fmt.Println(err)
			}
			break
		}

		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			cmd.EmptyLine()
			continue
		}

		if mainLoop {
			cmd.setInterrupted(false)
			s.ctx.UpdateHistory(line) // allow user to recall this line
		}

		var m liner.ModeApplier
		if !s.ctx.Forked() { // the terminal belongs to the main session
			m, _ = s.ctx.TerminalMode()
		}

		cmd.PreCmd(line)
		stop = s.OneCmd(line)
		stop = cmd.PostCmd(line, stop)
		if !stop {
			s.ctx.Flow = internal.FlowNone // PostCmd can decide to continue
			stop = !mainLoop && cmd.Interrupted()
		}

		s.ctx.RestoreMode(m)
		if stop {
			break
		}
	}

	return
}

// The following methods operate on the main session.
// Commands that can be executed via "go" should use the ones in Session (see AddSession).

// RunBlock runs a block of code in the main session (see Session.RunBlock)
func (cmd *Cmd) RunBlock(name string, body []string, args []string, newscope bool) (stop bool) {
	return cmd.main.RunBlock(name, body, args, newscope)
}

// SetVar sets a variable in the current function (or a global variable, outside of functions)
func (cmd *Cmd) SetVar(k string, v interface{}) {
	cmd.main.SetVar(k, v)
}

// UpdateVar allows to atomically change the value of a variable. The `update` callback receives the
// current value and should returns the new value.
func (cmd *Cmd) UpdateVar(k string, update func(string) interface{}) string {
	return cmd.main.UpdateVar(k, update)
}

// UnsetVar removes a variable from the current function
func (cmd *Cmd) UnsetVar(k string) {
	cmd.main.UnsetVar(k)
}

// ChangeVar sets a variable in the current function
// and calls the OnChange method
func (cmd *Cmd) ChangeVar(k string, v interface{}) {
	cmd.main.ChangeVar(k, v)
}

// GetVar return the value of the specified variable from the closest scope
func (cmd *Cmd) GetVar(k string) (string, bool) {
	return cmd.main.GetVar(k)
}

// GetBoolVar returns the value of the variable as boolean
func (cmd *Cmd) GetBoolVar(name string) (val bool) {
	return cmd.main.GetBoolVar(name)
}

// GetIntVar returns the value of the variable as int
func (cmd *Cmd) GetIntVar(name string) (val int) {
	return cmd.main.GetIntVar(name)
}

// SilentResult returns true if the command should be silent
// (not print results to the console, but only store in return variable)
func (cmd *Cmd) SilentResult() bool {
	return cmd.main.SilentResult()
}
