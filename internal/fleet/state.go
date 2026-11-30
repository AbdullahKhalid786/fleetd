package fleet

import (
	"fmt"
	"slices"
)

// State is the lifecycle state of a device (docs/spec.md section 5).
type State int

const (
	// Unknown is the zero value. It has no legal transitions, so a Device
	// whose State was never set cannot be leased or moved anywhere.
	Unknown State = iota
	Available
	Leased
	Recovering
	Quarantined
	Offline
)

// String returns the state's name as stored in the database.
func (s State) String() string {
	switch s {
	case Unknown:
		return "UNKNOWN"
	case Available:
		return "AVAILABLE"
	case Leased:
		return "LEASED"
	case Recovering:
		return "RECOVERING"
	case Quarantined:
		return "QUARANTINED"
	case Offline:
		return "OFFLINE"
	default:
		return fmt.Sprintf("State(%d)", int(s))
	}
}

// ParseState converts a name produced by String back into a State. It is
// used when reading the state column from the database.
func ParseState(name string) (State, error) {
	for _, s := range []State{Available, Leased, Recovering, Quarantined, Offline} {
		if s.String() == name {
			return s, nil
		}
	}
	return Unknown, fmt.Errorf("parse state %q: %w", name, ErrUnknownState)
}

// transitions lists, for each state, the states it may move to.
// It mirrors the table in docs/spec.md section 5 exactly; anything
// not listed here is illegal.
var transitions = map[State][]State{
	Available:   {Leased, Recovering, Offline},
	Leased:      {Recovering, Offline},
	Recovering:  {Available, Quarantined, Offline},
	Quarantined: {Recovering},
	Offline:     {Recovering},
}

// CanTransition reports whether moving from one state to another is allowed.
func CanTransition(from, to State) bool {
	return slices.Contains(transitions[from], to)
}
