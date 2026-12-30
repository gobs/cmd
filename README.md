cmd
===

A library to create shell-like command processors, slightly inspired by the Python cmd/cmd2 package

## Installation
    $ go get github.com/gobs/cmd

## Documentation
http://godoc.org/github.com/gobs/cmd

## Example

    import "github.com/gobs/cmd"
    
    // return true to stop command loop
    func Exit(line string) (stop bool) {
          fmt.Println("goodbye!")
          return true
    }
      
    // change the prompt
    func (cmd *Cmd) SetPrompt(line string) (stop bool) {
          cmd.Prompt = line
          return
    }
    
    // initialize Cmd structure
    commander := &cmd.Cmd{Prompt: "> ",}
    commander.Init()
    
    // add inline method
    commander.Add(cmd.Command{
          "ls",
          `list stuff`,
          func(line string) (stop bool) {
              fmt.Println("listing stuff")
              return
	  }})

    // add another command
    commander.Add(cmd.Command{
          Name: "prompt",
          Help: `Set prompt`,
          Call: commander.SetPrompt
          })
    
    // and one more
    commander.Add(cmd.Command{
          "exit",
          `terminate example`,
          Exit
	  })

    // start command loop
    commander.CmdLoop()

## Available commands

The command processor predefines a few useful commands, including function definitions and conditionals.

Use the `help` command to see the list of available commands.

Function definition is similart to bash functions:

    function test {
        echo Function name: $0
        echo Number of arguments: $#
        echo First argument: $1
        echo All arguments: $*
    }

but you can also define a very short function (one-liner):

    function oneliner echo "very short function"

Variables can be set/listed using the `var` command:

    > var catch 22

    > var catch
        catch: 22

    > echo $catch
        22

To unset/remove a variable use:

    > var -r catch
    > var -rm catch
    > var --remove catch

note that currently only "string" values are supported (i.e. `var x 1` is the same as `var x "1"`)

### Scope

Each function call has its own variables. Blocks (`if`, `repeat`, `foreach`) don't: they use the variables
of the function that contains them, and loops only add `index`, `count` and `item`.

A variable is visible in the function that sets it and in the functions called from there. These commands
decide where a variable is set:

    var name value      # in the current function (global, if not in a function)
    var -p name value   # in the caller of the current function (i.e. to return a value)
    var -g name value   # global

The same options are valid for `-r` (remove), `-incr` and `-decr`. Note that using `-incr` in a function,
on a variable that is not local, creates a local copy: use `-g -incr` to change a global variable.

## Leaving a function, a loop or the program

    return    # leave the current function (or the current script, see load)
    break     # leave the current loop
    stop      # leave the innermost function or loop
    exit      # terminate the program, from anywhere

## Goroutines

`go command` executes a command (or a function, or a block) in the background:

    go --start 5        # or go --pool 5: run up to 5 commands at the same time
    foreach (a b c) {
        go process $item
    }
    go --wait           # wait for all commands to complete

`go --wait` only works after `go --start` or `go --pool`: otherwise it prints an error and doesn't wait.

Each `go` command shares the global variables, but it gets a copy of the local ones, and the variables that it
sets are private. Use `var -g` to return a value, and `var -g -incr` to safely update a counter.
`exit` in a `go` command only terminates that command.

Application commands that use variables should be added with `AddSession`, and use the methods in `Session`
instead of the ones in `Cmd` (that always use the variables of the main session):

    commander.AddSession(cmd.SessionCommand{
          Name: "hello",
          Help: `say hello to $user`,
          Call: func(s *cmd.Session, line string) (stop bool) {
              user, _ := s.GetVar("user")
              s.SetVar("result", "hello " + user)
              return
          }})

Use `NewLocal` for any other state that commands can change (i.e. a client, or its settings). Each `go` command
gets its own copy, made by the function passed to `NewLocal`:

    client := cmd.NewLocal(commander, httpclient.NewHttpClient(url), (*httpclient.HttpClient).Clone)

    commander.AddSession(cmd.SessionCommand{
          Name: "header",
          Help: `set a header for the next requests`,
          Call: func(s *cmd.Session, line string) (stop bool) {
              name, value, _ := strings.Cut(line, " ")
              client.Get(s).Headers[name] = value
              return
          }})

Conditional flow with `if` and `else` commands:

    if (condition) {
        # true path
    } else {
        # false path
    }

The `else` block is optional:

    if (condition) {
        # only the truth
    }

And the short test:

    if (condition) echo "yes!"

## Conditions:

The simplest condition is the "non empty argument":

    if true echo "yes, it's true"

But if you are using a variable you need to quote it:

    if "$nonempty" echo "nonempty is not empty"

All other conditionals are in the form: `(cond arguments...)`:

    (z $var)        # $var is empty

    (n $var)        # $var is not empty

    (t $var)        # $var is true (true, 1, not-empty var)

    (f $var)        # $var is false (false, 0, empty empty)
 
    (eq $var val)   # $var == val

    (ne $var val)   # $var != val

    (gt $var val)   # $var > val

    (gte $var val)  # $var >= val

    (lt $var val)   # $var < val

    (lte $var val)  # $var <= val

    (startswith $var val) # $var starts with val
    (endswith $var val)   # $var ends with val
    (contains $var val)   # $var contains val

Conditions can also be negated with the "!" operator:

    if !true echo "not true"
    if !(contains $var val) echo val not in $var

As for variables, for now only string comparisons are supported.
