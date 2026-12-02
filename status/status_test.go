package status

import "testing"

func TestIsRunningIsTerminalIsStoppable(t *testing.T) {
	cases := []struct {
		s                  BatchStatus
		running, terminal  bool
		stoppable          bool
	}{
		{STARTING, true, false, true},
		{STARTED, true, false, true},
		{STOPPING, true, false, false},
		{STOPPED, false, true, false},
		{COMPLETED, false, true, false},
		{FAILED, false, true, false},
		{UNKNOWN, false, true, false},
	}
	for _, c := range cases {
		if got := c.s.IsRunning(); got != c.running {
			t.Errorf("%s.IsRunning()=%v want %v", c.s, got, c.running)
		}
		if got := c.s.IsTerminal(); got != c.terminal {
			t.Errorf("%s.IsTerminal()=%v want %v", c.s, got, c.terminal)
		}
		if got := c.s.IsStoppable(); got != c.stoppable {
			t.Errorf("%s.IsStoppable()=%v want %v", c.s, got, c.stoppable)
		}
	}
}

func TestCanTransitionTo(t *testing.T) {
	allowed := []struct{ from, to BatchStatus }{
		{STARTING, STARTED},
		{STARTING, STOPPING},
		{STARTING, STOPPED},
		{STARTING, COMPLETED},
		{STARTING, FAILED},
		{STARTED, STOPPING},
		{STARTED, STOPPED},
		{STARTED, COMPLETED},
		{STARTED, FAILED},
		{STOPPING, STOPPED},
		//Self transitions are harmless no-ops.
		{STARTED, STARTED},
		{STOPPED, STOPPED},
		{COMPLETED, COMPLETED},
	}
	for _, c := range allowed {
		if !c.from.CanTransitionTo(c.to) {
			t.Errorf("%s.CanTransitionTo(%s)=false want true", c.from, c.to)
		}
	}

	denied := []struct{ from, to BatchStatus }{
		//A stop marker must never go back to a running state.
		{STOPPING, STARTED},
		{STOPPING, STARTING},
		{STOPPING, COMPLETED},
		{STOPPING, FAILED},
		//Terminal states are immutable: a late save cannot resurrect them.
		{STOPPED, STARTED},
		{STOPPED, STARTING},
		{STOPPED, STOPPING},
		{STOPPED, COMPLETED},
		{STOPPED, FAILED},
		{COMPLETED, STARTED},
		{COMPLETED, STOPPING},
		{COMPLETED, STOPPED},
		{FAILED, STARTED},
		{FAILED, STOPPED},
		{UNKNOWN, STARTED},
		//A started execution cannot move backwards to STARTING.
		{STARTED, STARTING},
	}
	for _, c := range denied {
		if c.from.CanTransitionTo(c.to) {
			t.Errorf("%s.CanTransitionTo(%s)=true want false", c.from, c.to)
		}
	}
}
