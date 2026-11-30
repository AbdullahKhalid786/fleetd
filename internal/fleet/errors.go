package fleet

import (
	"errors"
	"fmt"
)

// ErrIllegalTransition is the sentinel for any move not in the transition
// table. Check for it with errors.Is.
var ErrIllegalTransition = errors.New("illegal state transition")

// ErrUnknownState is returned by ParseState for a name that is not a
// real state ("UNKNOWN" included: it is never stored).
var ErrUnknownState = errors.New("unknown state")

// TransitionError describes a rejected state change. Use errors.As to get
// at its fields.
type TransitionError struct {
	DeviceID string
	From     State
	To       State
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("device %s: illegal transition %s -> %s", e.DeviceID, e.From, e.To)
}

// Unwrap lets errors.Is(err, ErrIllegalTransition) match a *TransitionError.
func (e *TransitionError) Unwrap() error {
	return ErrIllegalTransition
}
