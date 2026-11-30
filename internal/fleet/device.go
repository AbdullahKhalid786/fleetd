package fleet

// Device is one physical board in the fleet. It is a plain value: the
// database is the source of truth, and callers load, change and save it.
// A Device is not safe for concurrent use.
type Device struct {
	ID     string
	Model  string
	HostID string
	Labels map[string]string
	State  State

	// ConsecutiveFailures counts failed recoveries in a row: it goes up on
	// Recovering -> Quarantined and back to 0 on Recovering -> Available.
	// It is for metrics and alerting only; no state decision depends on it.
	ConsecutiveFailures int
}

// Transition moves the device to state to. An illegal move returns a
// *TransitionError and leaves the device unchanged. A legal move also
// updates ConsecutiveFailures (see the field comment).
func (d *Device) Transition(to State) error {
	if !CanTransition(d.State, to) {
		return &TransitionError{DeviceID: d.ID, From: d.State, To: to}
	}
	from := d.State
	d.State = to
	switch {
	case from == Recovering && to == Quarantined:
		d.ConsecutiveFailures++
	case from == Recovering && to == Available:
		d.ConsecutiveFailures = 0
	}
	return nil
}

// SetLabel sets label k to v, creating the Labels map if it is nil.
func (d *Device) SetLabel(k, v string) {
	if d.Labels == nil {
		d.Labels = make(map[string]string)
	}
	d.Labels[k] = v
}
