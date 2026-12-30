package cmd

// Local is an application value that is private to each Session, for example the
// client used to send requests and its settings.
//
// A command started with "go" gets its own copy, made when the command starts:
// changing it doesn't affect the caller or the other commands.
type Local[T any] struct {
	initial T
	fork    func(T) T
}

// local is used to fork values of any type
type local interface {
	forkValue(v any) any
}

// NewLocal adds a value to the main session. It should be called after Cmd.Init and
// before executing any command.
//
// The fork function returns the copy to be used in a new session. It should duplicate everything
// that commands can modify. If it's nil the value is just assigned, that is enough for simple values
// or for pointers to something that is never modified.
func NewLocal[T any](cmd *Cmd, initial T, fork func(T) T) *Local[T] {
	l := &Local[T]{initial: initial, fork: fork}
	l.Set(cmd.main, initial)
	return l
}

// Get returns the value for this session
func (l *Local[T]) Get(s *Session) T {
	if v, ok := s.locals[l]; ok {
		return v.(T)
	}

	return l.initial
}

// Set replaces the value for this session
func (l *Local[T]) Set(s *Session, v T) {
	if s.locals == nil {
		s.locals = map[local]any{}
	}

	s.locals[l] = v
}

func (l *Local[T]) forkValue(v any) any {
	if l.fork == nil {
		return v
	}

	return l.fork(v.(T))
}
