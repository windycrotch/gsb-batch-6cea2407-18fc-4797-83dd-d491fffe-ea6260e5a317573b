package status

//BatchStatus status of job or step execution
type BatchStatus string

const (
	//STARTING represent beginning of a job or step execution
	STARTING BatchStatus = "STARTING"
	//STARTED job or step have been started and is running
	STARTED BatchStatus = "STARTED"
	//STOPPING job or step to be stopped
	STOPPING BatchStatus = "STOPPING"
	//STOPPED job or step have been stopped
	STOPPED BatchStatus = "STOPPED"
	//COMPLETED job or step have finished successfully
	COMPLETED BatchStatus = "COMPLETED"
	//FAILED job or step have failed
	FAILED BatchStatus = "FAILED"
	//UNKNOWN job or step have aborted due to unknown reason
	UNKNOWN BatchStatus = "UNKNOWN"
)

var statuses = map[BatchStatus]int{
	STARTING:  0,
	STARTED:   1,
	STOPPING:  2,
	STOPPED:   3,
	COMPLETED: 4,
	FAILED:    5,
	UNKNOWN:   6,
}

//IsRunning tells whether the status represents an execution that may still
//be actively running in some goroutine, i.e. its in-memory state may still be
//written back to the database.
func (s BatchStatus) IsRunning() bool {
	return s == STARTING || s == STARTED || s == STOPPING
}

//IsTerminal tells whether the status is a final state that must never be
//overwritten by a later write from an old execution.
func (s BatchStatus) IsTerminal() bool {
	return s == STOPPED || s == COMPLETED || s == FAILED || s == UNKNOWN
}

//IsStoppable tells whether a stop request is legal on an execution in this
//status. Only executions that have started and not reached a terminal state
//can be stopped. STOPPING is rejected on purpose so that a repeated stop
//request returns an explicit error instead of silently succeeding.
func (s BatchStatus) IsStoppable() bool {
	return s == STARTING || s == STARTED
}

//CanTransitionTo enforces the convergent state machine of job/step executions.
//The rules guarantee that:
//  - a terminal status (STOPPED/COMPLETED/FAILED/UNKNOWN) is immutable, so a
//    late save from an old execution can never resurrect a stopped execution;
//  - a stop marker (STOPPING) can only move forward to STOPPED, never back to
//    STARTING/STARTED;
//  - normal forward transitions among non-terminal states remain allowed.
func (s BatchStatus) CanTransitionTo(target BatchStatus) bool {
	if s == target {
		return true
	}
	if s.IsTerminal() {
		return false
	}
	//Once a stop has been requested the only legal forward move is STOPPED.
	if s == STOPPING {
		return target == STOPPED
	}
	//STARTING/STARTED may move to any later state, but never backwards to
	//STARTING once they have started.
	if s == STARTED && target == STARTING {
		return false
	}
	return true
}

func (s BatchStatus) And(other BatchStatus) BatchStatus {
	i1, ok1 := statuses[s]
	i2, ok2 := statuses[other]
	if ok1 && ok2 {
		if i1 < i2 {
			return other
		} else {
			return s
		}
	} else if ok1 {
		return other
	} else {
		return s
	}
}
