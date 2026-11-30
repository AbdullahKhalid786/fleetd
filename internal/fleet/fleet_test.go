package fleet

import (
	"errors"
	"maps"
	"testing"
)

// allStates includes Unknown so the exhaustive test also covers the zero value.
var allStates = []State{Unknown, Available, Leased, Recovering, Quarantined, Offline}

// legalMoves is written out independently of the transitions map, straight
// from the table in docs/spec.md section 5.
//
// Every move starts with ConsecutiveFailures = startFailures; wantFailures
// is the expected count afterwards.
const startFailures = 2

var legalMoves = []struct {
	from, to     State
	why          string
	wantFailures int
}{
	{Available, Leased, "reserve succeeds", startFailures},
	{Available, Recovering, "probe fails while idle", startFailures},
	{Available, Offline, "agent disconnected / device missing", startFailures},
	{Leased, Recovering, "release or lease expiry", startFailures},
	{Leased, Offline, "agent disconnected", startFailures},
	{Recovering, Available, "recovery succeeded", 0},
	{Recovering, Quarantined, "all recovery steps failed", startFailures + 1},
	{Recovering, Offline, "agent disconnected", startFailures},
	{Quarantined, Recovering, "admin action", startFailures},
	{Offline, Recovering, "device reappears", startFailures},
}

func TestTransitionLegal(t *testing.T) {
	for _, tc := range legalMoves {
		t.Run(tc.from.String()+"->"+tc.to.String(), func(t *testing.T) {
			d := Device{ID: "dev-1", State: tc.from, ConsecutiveFailures: startFailures}
			if err := d.Transition(tc.to); err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.why, err)
			}
			if d.State != tc.to {
				t.Errorf("State = %s, want %s", d.State, tc.to)
			}
			if d.ConsecutiveFailures != tc.wantFailures {
				t.Errorf("ConsecutiveFailures = %d, want %d", d.ConsecutiveFailures, tc.wantFailures)
			}
		})
	}
}

func TestTransitionIllegal(t *testing.T) {
	tests := []struct {
		name     string
		from, to State
	}{
		{"leased must be cleaned before reuse", Leased, Available},
		{"offline must be cleaned before reuse", Offline, Available},
		{"no double lease", Leased, Leased},
		{"quarantine only via recovery", Available, Quarantined},
		{"quarantined cannot be leased", Quarantined, Leased},
		{"quarantined needs admin recovery", Quarantined, Available},
		{"same state", Available, Available},
		{"zero value cannot be leased", Unknown, Leased},
		{"zero value cannot become available", Unknown, Available},
		{"nothing returns to unknown", Recovering, Unknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Device{ID: "dev-1", State: tc.from, ConsecutiveFailures: startFailures}
			err := d.Transition(tc.to)

			if !errors.Is(err, ErrIllegalTransition) {
				t.Fatalf("err = %v, want ErrIllegalTransition", err)
			}
			var te *TransitionError
			if !errors.As(err, &te) {
				t.Fatalf("err = %v, want *TransitionError", err)
			}
			if te.DeviceID != "dev-1" || te.From != tc.from || te.To != tc.to {
				t.Errorf("TransitionError = %+v, want {dev-1 %s %s}", *te, tc.from, tc.to)
			}
			if d.State != tc.from || d.ConsecutiveFailures != startFailures {
				t.Errorf("device changed on rejected move: State=%s ConsecutiveFailures=%d", d.State, d.ConsecutiveFailures)
			}
		})
	}
}

// TestCanTransitionExhaustive checks all 36 (from, to) pairs, so an extra
// or missing entry in the transitions map fails the test.
func TestCanTransitionExhaustive(t *testing.T) {
	legal := make(map[[2]State]bool)
	for _, m := range legalMoves {
		legal[[2]State{m.from, m.to}] = true
	}
	for _, from := range allStates {
		for _, to := range allStates {
			want := legal[[2]State{from, to}]
			if got := CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s, %s) = %v, want %v", from, to, got, want)
			}
		}
	}
}

func TestStateString(t *testing.T) {
	tests := []struct {
		s    State
		want string
	}{
		{Unknown, "UNKNOWN"},
		{Available, "AVAILABLE"},
		{Leased, "LEASED"},
		{Recovering, "RECOVERING"},
		{Quarantined, "QUARANTINED"},
		{Offline, "OFFLINE"},
		{State(42), "State(42)"},
	}
	for _, tc := range tests {
		if got := tc.s.String(); got != tc.want {
			t.Errorf("State(%d).String() = %q, want %q", int(tc.s), got, tc.want)
		}
	}
}

func TestTransitionErrorMessage(t *testing.T) {
	err := &TransitionError{DeviceID: "esp32-1", From: Leased, To: Available}
	want := "device esp32-1: illegal transition LEASED -> AVAILABLE"
	if got := err.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestConsecutiveFailuresSequence walks a device through two failed
// recoveries and one successful one, checking the count at each step.
func TestConsecutiveFailuresSequence(t *testing.T) {
	d := Device{ID: "dev-1", State: Recovering}
	steps := []struct {
		to   State
		want int
	}{
		{Quarantined, 1}, // first failed recovery
		{Recovering, 1},  // admin retry: unchanged
		{Quarantined, 2}, // second failure in a row
		{Recovering, 2},
		{Available, 0},   // success resets the streak
		{Recovering, 0},  // probe fails while idle: unchanged
		{Quarantined, 1}, // a new streak starts at 1
	}
	for i, s := range steps {
		if err := d.Transition(s.to); err != nil {
			t.Fatalf("step %d (-> %s): %v", i, s.to, err)
		}
		if d.ConsecutiveFailures != s.want {
			t.Errorf("step %d (-> %s): ConsecutiveFailures = %d, want %d", i, s.to, d.ConsecutiveFailures, s.want)
		}
	}
}

func TestSetLabel(t *testing.T) {
	var d Device // zero value: Labels is nil
	d.SetLabel("board", "esp32s3")
	d.SetLabel("flash", "16MB")
	d.SetLabel("board", "esp32s3-devkitc") // overwrite

	want := map[string]string{"board": "esp32s3-devkitc", "flash": "16MB"}
	if !maps.Equal(d.Labels, want) {
		t.Errorf("Labels = %v, want %v", d.Labels, want)
	}
}

func TestParseState(t *testing.T) {
	for _, s := range []State{Available, Leased, Recovering, Quarantined, Offline} {
		got, err := ParseState(s.String())
		if err != nil || got != s {
			t.Errorf("ParseState(%q) = %v, %v; want %v", s.String(), got, err, s)
		}
	}
	for _, bad := range []string{"", "UNKNOWN", "available", "State(9)"} {
		if _, err := ParseState(bad); !errors.Is(err, ErrUnknownState) {
			t.Errorf("ParseState(%q) err = %v, want ErrUnknownState", bad, err)
		}
	}
}
