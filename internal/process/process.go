package process

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gwaylib/errors"
	"github.com/gwaysys/supd/internal/config"
	"github.com/gwaysys/supd/internal/events"
	"github.com/gwaysys/supd/internal/logger"
	"github.com/gwaysys/supd/internal/signals"
	log "github.com/sirupsen/logrus"
)

type ProcessState int

const (
	STOPPED  ProcessState = iota
	STARTING              = 10
	RUNNING               = 20
	BACKOFF               = 30
	STOPPING              = 40
	EXITED                = 100
	FATAL                 = 200
	UNKNOWN               = 1000
)

func (p ProcessState) String() string {
	switch p {
	case STOPPED:
		return "STOPPED"
	case STARTING:
		return "STARTING"
	case RUNNING:
		return "RUNNING"
	case BACKOFF:
		return "BACKOFF"
	case STOPPING:
		return "STOPPING"
	case EXITED:
		return "EXITED"
	case FATAL:
		return "FATAL"
	default:
		return "UNKNOWN"
	}
}

// Process owns the whole lifecycle of one managed program.
//
// Concurrency model:
//
//   - At most one "runner" goroutine (runLoop) is alive for a process at a
//     time. It is the only goroutine that spawns/waits/restarts the child.
//   - All mutable fields below are protected by lock. The runner never
//     holds the lock while it blocks (exec.Cmd.Start/Wait, sleeps, signals).
//   - stopByUser is a terminal latch for the current run: once Stop accepts
//     a stop request, the runner will not spawn a new child. Only an
//     explicit Start clears it.
type Process struct {
	supervisor_id string
	config        *config.ConfigEntry
	cmd           *exec.Cmd
	pid           int
	startTime     time.Time
	stopTime      time.Time
	state         ProcessState
	// inStart is true while a runner goroutine owns the lifecycle.
	inStart bool
	// stopByUser is latched by Stop and only cleared by Start.
	stopByUser bool
	// stopCh is closed by Stop to interrupt the runner's waits.
	stopCh       chan struct{}
	stopChClosed bool
	// runDone is closed when the current runner exits.
	runDone chan struct{}
	// last exit information of the most recent child
	exitCode int
	hasExit  bool

	retryTimes int32
	lock       sync.RWMutex
	stdin      io.WriteCloser
	StdoutLog  logger.Logger
	StderrLog  logger.Logger
}

func NewProcess(supervisor_id string, config *config.ConfigEntry) *Process {
	proc := &Process{supervisor_id: supervisor_id,
		config:     config,
		cmd:        nil,
		startTime:  time.Unix(0, 0),
		stopTime:   time.Unix(0, 0),
		state:      STOPPED,
		inStart:    false,
		stopByUser: false,
		retryTimes: 0}
	return proc
}

func (p *Process) GetConfig() *config.ConfigEntry {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.config
}

func (p *Process) SetConfig(entry *config.ConfigEntry) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.config = entry
}

// Start launches the supervision runner.
//
// Args:
//
//	wait - true, block until the first start attempt succeeded (RUNNING) or
//	       failed terminally (FATAL), or the start was interrupted by a stop.
func (p *Process) Start(wait bool) {
	log.WithFields(log.Fields{"program": p.GetName()}).Info("try to start program")

	started := make(chan bool, 1)
	for {
		p.lock.Lock()
		if p.inStart {
			if !p.stopByUser {
				p.lock.Unlock()
				log.WithFields(log.Fields{"program": p.GetName()}).Info("Don't start program again, program is already started")
				return
			}
			// A stop is in progress: serialize behind it, then start fresh.
			// This makes concurrent stop/start deterministic: the runner
			// that the stop targeted is completely gone before the new
			// one is allowed to spawn a child.
			done := p.runDone
			p.lock.Unlock()
			if done != nil {
				<-done
			}
			continue
		}

		p.stopByUser = false
		p.inStart = true
		p.stopCh = make(chan struct{})
		p.stopChClosed = false
		p.runDone = make(chan struct{})
		p.retryTimes = 0
		p.hasExit = false
		p.exitCode = 0
		p.state = STOPPED
		p.pid = 0
		p.cmd = nil
		done := p.runDone
		p.lock.Unlock()

		go p.runLoop(started, done)
		break
	}

	if wait {
		<-started
	}
}

// Restart is the internal restart used by Remove/Restart RPCs: unlike a
// user-initiated Stop, the operator explicitly asked for the program to be
// running afterwards, so the stop latch must not block the new start.
func (p *Process) Restart(wait bool) {
	p.Stop(true)
	p.Start(wait)
}

func (p *Process) GetName() string {
	entry := p.GetConfig()
	if entry.IsProgram() {
		return entry.GetProgramName()
	} else if entry.IsEventListener() {
		return entry.GetEventListenerName()
	} else {
		return ""
	}
}

func (p *Process) GetGroup() string {
	return p.GetConfig().Group
}

func (p *Process) GetDescription() string {
	p.lock.RLock()
	defer p.lock.RUnlock()
	if p.state == RUNNING && p.pid != 0 {
		seconds := int(time.Now().Sub(p.startTime).Seconds())
		minutes := seconds / 60
		hours := minutes / 60
		days := hours / 24
		if days > 0 {
			return fmt.Sprintf("pid %d, uptime %d days, %d:%02d:%02d", p.pid, days, hours%24, minutes%60, seconds%60)
		}
		return fmt.Sprintf("pid %d, uptime %d:%02d:%02d", p.pid, hours%24, minutes%60, seconds%60)
	} else if p.state != STOPPED {
		return p.stopTime.Format(time.RFC3339)
	}
	return ""
}

func (p *Process) GetExitstatus() int {
	p.lock.RLock()
	defer p.lock.RUnlock()

	if !p.hasExit {
		return 0
	}
	switch p.state {
	case EXITED, BACKOFF, FATAL:
		return p.exitCode
	}
	return 0
}

func (p *Process) GetPid() int {
	p.lock.RLock()
	defer p.lock.RUnlock()

	// Only report a pid for states in which a live child actually exists.
	// BACKOFF/EXITED/FATAL/STOPPED/STOPPING report 0 so ctl never shows a
	// stale pid for a child that has already exited.
	switch p.state {
	case STARTING, RUNNING:
		return p.pid
	}
	return 0
}

// Get the process state
func (p *Process) GetState() ProcessState {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.state
}

func (p *Process) GetStartTime() time.Time {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.startTime
}

func (p *Process) GetStopTime() time.Time {
	p.lock.RLock()
	defer p.lock.RUnlock()
	switch p.state {
	case STARTING, RUNNING, STOPPING:
		return time.Unix(0, 0)
	default:
		return p.stopTime
	}
}

func (p *Process) GetStdoutLogfile() string {
	file_name := p.GetConfig().GetStringExpression("stdout_logfile", "/dev/null")
	expand_file, err := Path_expand(file_name)
	if err != nil {
		return file_name
	}
	return expand_file
}

func (p *Process) GetStderrLogfile() string {
	file_name := p.GetConfig().GetStringExpression("stderr_logfile", "/dev/null")
	expand_file, err := Path_expand(file_name)
	if err != nil {
		return file_name
	}
	return expand_file
}

func (p *Process) getStartSeconds() int64 {
	return int64(p.GetConfig().GetInt("startsecs", 1))
}

func (p *Process) getRestartPause() int {
	return p.GetConfig().GetInt("restartpause", 0)
}

func (p *Process) getStartRetries() int32 {
	retries := int32(p.GetConfig().GetInt("startretries", 3))
	if retries < 1 {
		retries = 1
	}
	return retries
}

func (p *Process) IsAutoStart() bool {
	return p.GetConfig().GetString("autostart", "true") == "true"
}

func (p *Process) GetPriority() int {
	return p.GetConfig().GetInt("priority", 999)
}

func (p *Process) getNumberProcs() int {
	return p.GetConfig().GetInt("numprocs", 1)
}

func (p *Process) SendProcessStdin(chars string) error {
	p.lock.RLock()
	stdin := p.stdin
	state := p.state
	p.lock.RUnlock()

	if state != RUNNING {
		return fmt.Errorf("NO_FILE")
	}
	if stdin == nil {
		return fmt.Errorf("NO_FILE")
	}
	_, err := stdin.Write([]byte(chars))
	return err
}

// check if the process should be restarted automatically
func (p *Process) isAutoRestart() bool {
	autoRestart := p.GetConfig().GetString("autorestart", "unexpected")

	if autoRestart == "false" {
		return false
	} else if autoRestart == "true" {
		return true
	} else {
		p.lock.RLock()
		hasExit := p.hasExit
		exitCode := p.exitCode
		p.lock.RUnlock()
		if !hasExit {
			return false
		}
		//If unexpected, the process will be restarted when the program exits
		//with an exit code that is not one of the exit codes associated with
		//this process’ configuration (see exitcodes).
		return exitCode != -1 && !p.inExitCodes(exitCode)
	}
}

func (p *Process) inExitCodes(exitCode int) bool {
	for _, code := range p.getExitCodes() {
		if code == exitCode {
			return true
		}
	}
	return false
}

func (p *Process) getExitCodes() []int {
	strExitCodes := strings.Split(p.GetConfig().GetString("exitcodes", "0,2"), ",")
	result := make([]int, 0)
	for _, val := range strExitCodes {
		i, err := strconv.Atoi(val)
		if err == nil {
			result = append(result, i)
		}
	}
	return result
}

// exitCodeOf extracts the exit status from a finished command.
func exitCodeOf(cmd *exec.Cmd) int {
	if cmd == nil || cmd.ProcessState == nil {
		return -1
	}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
		return status.ExitStatus()
	}
	return -1
}

// create Command object for the program.
//
// The runner goroutine is the only caller. Nothing is shared with observers
// until the command is started and published under the lock.
func (p *Process) createProgramCommand() (cmd *exec.Cmd, err error) {
	// it will panic when configuration is error, but supd need to work stable because it is a daemo process.
	defer func() {
		if e := recover(); e != nil {
			debug.PrintStack()
			// make an error to return
			err = errors.New("panic").As(e)
		}
	}()

	entry := p.GetConfig()
	args, err := parseCommand(entry.GetStringExpression("command", ""))
	if err != nil {
		return nil, err
	}
	cmd = exec.Command(args[0])
	if len(args) > 1 {
		cmd.Args = args
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if p.setUser(cmd) != nil {
		log.WithFields(log.Fields{"user": entry.GetString("user", "")}).Error("fail to run as user")
		return nil, fmt.Errorf("fail to set user")
	}
	set_deathsig(cmd.SysProcAttr)
	p.setEnv(cmd)
	p.setDir(cmd)
	if err := p.setLog(cmd); err != nil {
		return nil, err
	}

	stdin, _ := cmd.StdinPipe()
	p.lock.Lock()
	p.stdin = stdin
	p.lock.Unlock()
	return cmd, nil
}

// setLoggerPid points the attempt loggers at the live child pid.
func (p *Process) setLoggerPid(pid int) {
	p.lock.RLock()
	stdoutLog := p.StdoutLog
	stderrLog := p.StderrLog
	p.lock.RUnlock()

	if stdoutLog != nil {
		stdoutLog.SetPid(pid)
	}
	if stderrLog != nil && stderrLog != stdoutLog {
		stderrLog.SetPid(pid)
	}
}

// clearRunningIdentity drops the pid/cmd of a child that is gone, so that
// ctl and events never observe a stale pid.
func (p *Process) clearRunningIdentity() {
	p.lock.Lock()
	p.pid = 0
	p.cmd = nil
	p.lock.Unlock()
}

// releaseAttemptResources closes the stdin pipe and log handles of an
// attempt, so a later start never re-uses a dead handle.
func (p *Process) releaseAttemptResources() {
	p.lock.Lock()
	stdin := p.stdin
	stdoutLog := p.StdoutLog
	stderrLog := p.StderrLog
	p.stdin = nil
	p.StdoutLog = nil
	p.StderrLog = nil
	p.lock.Unlock()

	if stdin != nil {
		stdin.Close()
	}
	if stderrLog != nil && stderrLog != stdoutLog {
		stderrLog.Close()
	}
	if stdoutLog != nil {
		stdoutLog.Close()
	}
}

func (p *Process) addRetry() int32 {
	p.lock.Lock()
	p.retryTimes++
	retry := p.retryTimes
	p.lock.Unlock()
	return retry
}

func (p *Process) resetRetry() {
	p.lock.Lock()
	p.retryTimes = 0
	p.lock.Unlock()
}

func (p *Process) getRetryTimes() int32 {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.retryTimes
}

func (p *Process) retryLimitReached() bool {
	return p.getRetryTimes() >= p.getStartRetries()
}

func (p *Process) isStopByUser() bool {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.stopByUser
}

// sleepInterruptible sleeps for d unless a stop request arrives first.
// It returns true when the full duration elapsed, false when interrupted.
func (p *Process) sleepInterruptible(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	p.lock.RLock()
	ch := p.stopCh
	p.lock.RUnlock()
	if ch == nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ch:
		return false
	}
}

// stateSnapshot carries the values needed to emit a coherent state event.
type stateSnapshot struct {
	from     ProcessState
	pid      int
	tries    int32
	exitCode int
	hasExit  bool
}

// takeSnapshot must be called with the lock held.
func (p *Process) takeSnapshot(from ProcessState) stateSnapshot {
	return stateSnapshot{
		from:     from,
		pid:      p.pid,
		tries:    p.retryTimes,
		exitCode: p.exitCode,
		hasExit:  p.hasExit,
	}
}

// setState changes the state and emits the matching event. The lock is not
// held while the event is delivered, so event listeners can never deadlock
// the lifecycle.
func (p *Process) setState(to ProcessState) {
	p.lock.Lock()
	from := p.state
	if from == to {
		p.lock.Unlock()
		return
	}
	p.state = to
	snap := p.takeSnapshot(from)
	p.lock.Unlock()

	p.emitStateEvent(to, snap)
}

func (p *Process) emitStateEvent(to ProcessState, snap stateSnapshot) {
	entry := p.GetConfig()
	if !entry.IsProgram() {
		return
	}
	progName := entry.GetProgramName()
	groupName := entry.GetGroupName()
	from := snap.from.String()

	switch to {
	case STARTING:
		events.EmitEvent(events.CreateProcessStartingEvent(progName, groupName, from, int(snap.tries)))
	case RUNNING:
		events.EmitEvent(events.CreateProcessRunningEvent(progName, groupName, from, snap.pid))
	case BACKOFF:
		events.EmitEvent(events.CreateProcessBackoffEvent(progName, groupName, from, int(snap.tries)))
	case STOPPING:
		events.EmitEvent(events.CreateProcessStoppingEvent(progName, groupName, from, snap.pid))
	case EXITED:
		expected := 0
		if snap.hasExit && p.inExitCodes(snap.exitCode) {
			expected = 1
		}
		events.EmitEvent(events.CreateProcessExitedEvent(progName, groupName, from, expected, snap.pid))
	case FATAL:
		events.EmitEvent(events.CreateProcessFatalEvent(progName, groupName, from))
	case STOPPED:
		events.EmitEvent(events.CreateProcessStoppedEvent(progName, groupName, from, snap.pid))
	case UNKNOWN:
		events.EmitEvent(events.CreateProcessUnknownEvent(progName, groupName, from))
	}
}

// monitorProgramIsRunning promotes STARTING to RUNNING once the child has
// stayed alive for startsecs. It never promotes a child that already exited
// or a process the user is stopping.
func (p *Process) monitorProgramIsRunning(endTime time.Time, programExited *int32, monitorDone chan struct{}, notify func(bool)) {
	defer close(monitorDone)

	if wait := time.Until(endTime); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-p.stopChSnapshot():
			// stopping: fall through to the guarded check below
		}
	}

	p.lock.Lock()
	if atomic.LoadInt32(programExited) != 0 || p.state != STARTING || p.stopByUser {
		p.lock.Unlock()
		return
	}
	from := p.state
	p.state = RUNNING
	snap := p.takeSnapshot(from)
	p.lock.Unlock()

	p.emitStateEvent(RUNNING, snap)
	log.WithFields(log.Fields{"program": p.GetName()}).Info("success to start program")
	notify(true)
}

func (p *Process) stopChSnapshot() <-chan struct{} {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.stopCh
}

// runLoop is the single owner of the child lifecycle for one Start() call.
func (p *Process) runLoop(started chan bool, done chan struct{}) {
	var notifyOnce sync.Once
	notify := func(ok bool) {
		notifyOnce.Do(func() {
			select {
			case started <- ok:
			default:
			}
		})
	}

	defer func() {
		p.lock.Lock()
		var stopSnap *stateSnapshot
		if p.stopByUser && p.state != STOPPED {
			from := p.state
			p.state = STOPPED
			p.stopTime = time.Now()
			p.pid = 0
			p.exitCode = 0
			p.hasExit = false
			p.cmd = nil
			snap := p.takeSnapshot(from)
			stopSnap = &snap
		}
		p.inStart = false
		p.stopCh = nil
		p.cmd = nil
		p.lock.Unlock()

		if stopSnap != nil {
			p.emitStateEvent(STOPPED, *stopSnap)
		}
		notify(false)
		close(done)
	}()

	for {
		if p.isStopByUser() {
			break
		}
		if p.getRetryTimes() > 0 {
			if pause := p.getRestartPause(); pause > 0 {
				log.WithFields(log.Fields{"program": p.GetName()}).Infof("don't restart the program, start it after %d seconds", pause)
				if !p.sleepInterruptible(time.Duration(pause) * time.Second) {
					break
				}
			}
		}
		if p.isStopByUser() {
			break
		}

		p.addRetry()
		p.setState(STARTING)
		startSecs := p.getStartSeconds()

		cmd, err := p.createProgramCommand()
		if err != nil {
			log.WithFields(log.Fields{"program": p.GetName()}).Info("fail to start program with error:", errors.As(err))
			p.releaseAttemptResources()
			p.clearRunningIdentity()
			if p.retryLimitReached() {
				p.setState(FATAL)
				notify(false)
				break
			}
			p.setState(BACKOFF)
			continue
		}

		// The spawn decision and the actual spawn happen under the same
		// lock that Stop uses to latch stopByUser. Therefore either Stop
		// wins (no child is ever created) or the child exists and is
		// published before Stop looks for a pid to signal.
		p.lock.Lock()
		if p.stopByUser {
			p.lock.Unlock()
			log.WithFields(log.Fields{"program": p.GetName()}).Info("stop requested before the program started, don't start it")
			p.releaseAttemptResources()
			p.clearRunningIdentity()
			break
		}
		err = cmd.Start()
		if err == nil {
			p.startTime = time.Now()
			p.cmd = cmd
			if cmd.Process != nil {
				p.pid = cmd.Process.Pid
			}
		}
		p.lock.Unlock()

		if err != nil {
			log.WithFields(log.Fields{"program": p.GetName()}).Info("fail to start program with error:", errors.As(err))
			p.releaseAttemptResources()
			p.clearRunningIdentity()
			if p.retryLimitReached() {
				p.setState(FATAL)
				notify(false)
				break
			}
			p.setState(BACKOFF)
			continue
		}

		p.setLoggerPid(p.GetPid())
		log.WithFields(log.Fields{"program": p.GetName()}).Debug("wait program exit")

		programExited := int32(0)
		monitorDone := make(chan struct{})
		if startSecs <= 0 {
			// startsecs=0: the program needn't stay running for any
			// particular amount of time.
			p.resetRetry()
			p.setState(RUNNING)
			notify(true)
			close(monitorDone)
		} else {
			endTime := time.Now().Add(time.Duration(startSecs) * time.Second)
			go p.monitorProgramIsRunning(endTime, &programExited, monitorDone, notify)
		}

		waitErr := cmd.Wait()
		if waitErr != nil {
			log.WithFields(log.Fields{"program": p.GetName()}).Warn("program exited", errors.As(waitErr, cmd.Path))
		} else if cmd.ProcessState != nil {
			log.WithFields(log.Fields{"program": p.GetName()}).Infof("program stopped with status:%v", cmd.ProcessState)
		} else {
			log.WithFields(log.Fields{"program": p.GetName()}).Info("program stopped")
		}
		atomic.StoreInt32(&programExited, 1)
		<-monitorDone

		code := exitCodeOf(cmd)
		runningBeforeExit := p.GetState() == RUNNING
		exited := p.settleChildExit(code, runningBeforeExit)
		p.releaseAttemptResources()

		if runningBeforeExit {
			if exited {
				log.WithFields(log.Fields{"program": p.GetName()}).Infof("program exited with code %d", code)
			}
			if p.isStopByUser() {
				break
			}
			if !p.isAutoRestart() {
				log.WithFields(log.Fields{"program": p.GetName()}).Info("Don't start the stopped program because its autorestart flag is false")
				break
			}
			// It ran successfully, so a new run starts a fresh retry budget.
			p.resetRetry()
			continue
		}

		// The child died inside the start window.
		if p.isStopByUser() {
			break
		}
		if p.retryLimitReached() {
			p.setState(FATAL)
			notify(false)
			break
		}
	}
}

// settleChildExit records the exit code and moves the visible state out of
// RUNNING/STARTING. It returns true when an EXITED transition was emitted.
// Clearing the pid is atomic with the transition, so ctl and events never
// disagree about whether the child still exists.
func (p *Process) settleChildExit(code int, runningBeforeExit bool) bool {
	p.lock.Lock()
	p.exitCode = code
	p.hasExit = true
	p.stopTime = time.Now()
	p.pid = 0
	p.cmd = nil
	from := p.state
	exited := false
	if runningBeforeExit && from == RUNNING {
		p.state = EXITED
		exited = true
	}
	snap := p.takeSnapshot(from)
	p.lock.Unlock()

	if exited {
		p.emitStateEvent(EXITED, snap)
	}
	return exited
}

// send signal to the process
//
// Args:
//
//	sig - the signal to the process
//	sigChildren - true: send the signal to the process and its children proess
func (p *Process) Signal(sig os.Signal, sigChildren bool) error {
	return p.sendSignalToCurrent(sig, sigChildren)
}

func (p *Process) sendSignalToCurrent(sig os.Signal, sigChildren bool) error {
	p.lock.RLock()
	cmd := p.cmd
	state := p.state
	p.lock.RUnlock()
	if cmd == nil || cmd.Process == nil {
		return fmt.Errorf("process is not started")
	}
	if state != STARTING && state != RUNNING && state != STOPPING {
		return fmt.Errorf("process is not running")
	}
	return signals.Kill(cmd.Process, sig, sigChildren)
}

func (p *Process) setEnv(cmd *exec.Cmd) {
	env := p.GetConfig().GetEnv("environment")
	if len(env) != 0 {
		cmd.Env = append(os.Environ(), env...)
	} else {
		cmd.Env = os.Environ()
	}
}

func (p *Process) setDir(cmd *exec.Cmd) {
	dir := p.GetConfig().GetStringExpression("directory", "")
	if dir != "" {
		cmd.Dir = dir
	}
}

func (p *Process) setLog(cmd *exec.Cmd) error {
	entry := p.GetConfig()
	if entry.IsProgram() {
		var err error
		stdoutLog, err := p.createLogger(
			p.GetStdoutLogfile(),
			int64(entry.GetBytes("stdout_logfile_maxbytes", 50*1024*1024)),
			entry.GetInt("stdout_logfile_backups", 10),
			p.createStdoutLogEventEmitter(),
		)
		if err != nil {
			return err
		}
		capture_bytes := entry.GetBytes("stdout_capture_maxbytes", 0)
		if capture_bytes > 0 {
			log.WithFields(log.Fields{"program": entry.GetProgramName()}).Info("capture stdout process communication")
			stdoutLog = logger.NewLogCaptureLogger(stdoutLog,
				capture_bytes,
				"PROCESS_COMMUNICATION_STDOUT",
				p.GetName(),
				p.GetGroup())
		}
		cmd.Stdout = stdoutLog

		var stderrLog logger.Logger
		if entry.GetBool("redirect_stderr", false) {
			stderrLog = stdoutLog
		} else {
			stderrLog, err = p.createLogger(
				p.GetStderrLogfile(),
				int64(entry.GetBytes("stderr_logfile_maxbytes", 50*1024*1024)),
				entry.GetInt("stderr_logfile_backups", 10),
				p.createStderrLogEventEmitter(),
			)
			if err != nil {
				stdoutLog.Close()
				return errors.As(err)
			}
		}

		capture_bytes = entry.GetBytes("stderr_capture_maxbytes", 0)
		if capture_bytes > 0 {
			log.WithFields(log.Fields{"program": entry.GetProgramName()}).Info("capture stderr process communication")
			stderrLog = logger.NewLogCaptureLogger(stdoutLog,
				capture_bytes,
				"PROCESS_COMMUNICATION_STDERR",
				p.GetName(),
				p.GetGroup())
		}
		cmd.Stderr = stderrLog

		p.lock.Lock()
		p.StdoutLog = stdoutLog
		p.StderrLog = stderrLog
		p.lock.Unlock()

	} else if entry.IsEventListener() {
		in, err := cmd.StdoutPipe()
		if err != nil {
			log.WithFields(log.Fields{"eventListener": entry.GetEventListenerName()}).Error("fail to get stdin")
			return nil
		}
		out, err := cmd.StdinPipe()
		if err != nil {
			log.WithFields(log.Fields{"eventListener": entry.GetEventListenerName()}).Error("fail to get stdout")
			return nil
		}
		eventNames := strings.Split(entry.GetString("events", ""), ",")
		for i, event := range eventNames {
			eventNames[i] = strings.TrimSpace(event)
		}
		cmd.Stderr = os.Stderr

		p.registerEventListener(entry.GetEventListenerName(),
			eventNames,
			in,
			out)
	}

	return nil
}

func (p *Process) createStdoutLogEventEmitter() logger.LogEventEmitter {
	entry := p.GetConfig()
	if entry.GetBytes("stdout_capture_maxbytes", 0) <= 0 && entry.GetBool("stdout_events_enabled", false) {
		return logger.NewStdoutLogEventEmitter(entry.GetProgramName(), entry.GetGroupName(), func() int {
			return p.GetPid()
		})
	}
	return logger.NewNullLogEventEmitter()
}

func (p *Process) createStderrLogEventEmitter() logger.LogEventEmitter {
	entry := p.GetConfig()
	if entry.GetBytes("stderr_capture_maxbytes", 0) <= 0 && entry.GetBool("stderr_events_enabled", false) {
		return logger.NewStdoutLogEventEmitter(entry.GetProgramName(), entry.GetGroupName(), func() int {
			return p.GetPid()
		})
	}
	return logger.NewNullLogEventEmitter()
}

func (p *Process) registerEventListener(eventListenerName string,
	_events []string,
	stdin io.Reader,
	stdout io.Writer) {
	eventListener := events.NewEventListener(eventListenerName,
		p.supervisor_id,
		stdin,
		stdout,
		p.GetConfig().GetInt("buffer_size", 100))
	events.RegisterEventListener(eventListenerName, _events, eventListener)
}

func (p *Process) unregisterEventListener(eventListenerName string) {
	events.UnregisterEventListener(eventListenerName)
}

func (p *Process) createLogger(logFile string, maxBytes int64, backups int, logEventEmitter logger.LogEventEmitter) (logger.Logger, error) {
	return logger.NewLogger(p.GetName(), logFile, logger.NewNullLocker(), maxBytes, backups, logEventEmitter)
}

func (p *Process) setUser(cmd *exec.Cmd) error {
	entry := p.GetConfig()
	userName := entry.GetString("user", "")
	if len(userName) == 0 {
		return nil
	}

	//check if group is provided
	pos := strings.Index(userName, ":")
	groupName := ""
	if pos != -1 {
		groupName = userName[pos+1:]
		userName = userName[0:pos]
	}
	u, err := user.Lookup(userName)
	if err != nil {
		return err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil && groupName == "" {
		return err
	}
	if groupName != "" {
		g, err := user.LookupGroup(groupName)
		if err != nil {
			return err
		}
		gid, err = strconv.ParseUint(g.Gid, 10, 32)
		if err != nil {
			return err
		}
	}
	set_user_id(cmd.SysProcAttr, uint32(uid), uint32(gid))
	return nil
}

// stopSignals returns the stopsignal list. An empty setting falls back to the
// supervisor default, TERM.
func (p *Process) stopSignals() []string {
	raw := p.GetConfig().GetString("stopsignal", "")
	fields := strings.Fields(strings.Replace(raw, ",", " ", -1))
	if len(fields) == 0 {
		return []string{"TERM"}
	}
	return fields
}

// Stop terminates the program and latches "stopped by user" so that no
// automatic restart can bring it back. It only returns once the runner has
// finished (when wait is true), so callers may Start again immediately.
func (p *Process) Stop(wait bool) {
	log.WithFields(log.Fields{"program": p.GetName()}).Info("stop the program")

	p.lock.Lock()
	if !p.inStart {
		// No runner: make STOPPED the visible state right away.
		p.stopByUser = true
		changed := p.state != STOPPED
		from := p.state
		p.state = STOPPED
		p.stopTime = time.Now()
		p.pid = 0
		p.exitCode = 0
		p.hasExit = false
		p.cmd = nil
		snap := p.takeSnapshot(from)
		p.lock.Unlock()
		if changed {
			p.emitStateEvent(STOPPED, snap)
		}
		return
	}

	if p.stopByUser {
		// Another Stop (or concurrent Stop) already owns the shutdown.
		done := p.runDone
		p.lock.Unlock()
		if wait && done != nil {
			<-done
		}
		return
	}

	p.stopByUser = true
	if !p.stopChClosed && p.stopCh != nil {
		close(p.stopCh)
		p.stopChClosed = true
	}
	done := p.runDone
	cur := p.state
	p.lock.Unlock()

	stopSequence := func() {
		if cur == STARTING || cur == RUNNING {
			p.setState(STOPPING)
		}
		waitsecs := time.Duration(p.GetConfig().GetInt("stopwaitsecs", 10)) * time.Second
		stopasgroup := p.GetConfig().GetBool("stopasgroup", false)
		killasgroup := p.GetConfig().GetBool("killasgroup", stopasgroup)
		if stopasgroup && !killasgroup {
			log.WithFields(log.Fields{"program": p.GetName()}).Error("Cannot set stopasgroup=true and killasgroup=false")
		}

		for _, name := range p.stopSignals() {
			if channelClosed(done) {
				return
			}
			sig, err := signals.ToSignal(name)
			if err != nil {
				log.WithFields(log.Fields{"program": p.GetName(), "signal": name}).Info("error stop signal to program")
				continue
			}
			log.WithFields(log.Fields{"program": p.GetName(), "signal": name}).Info("send stop signal to program")
			if err := p.sendSignalToCurrent(sig, stopasgroup); err != nil {
				log.WithFields(log.Fields{"program": p.GetName(), "signal": name}).Info("stop signal was not delivered:", err)
			}
			if waitChannel(done, waitsecs) {
				return
			}
		}

		// All configured signals timed out: force kill.
		if !channelClosed(done) {
			log.WithFields(log.Fields{"program": p.GetName()}).Warn("stop signals timed out, kill the program")
			if err := p.sendSignalToCurrent(syscall.SIGKILL, killasgroup); err != nil {
				log.WithFields(log.Fields{"program": p.GetName()}).Info("kill signal was not delivered:", err)
			}
		}
	}

	if wait {
		stopSequence()
		<-done
		p.ensureStopped()
		return
	}

	// Do not block the RPC caller: stopByUser is already latched, so no
	// restart can happen while the signal sequence completes.
	go func() {
		stopSequence()
		<-done
		p.ensureStopped()
	}()
}

// ensureStopped forces the observable state to STOPPED after the runner has
// exited, covering the case where the runner finished into EXITED/BACKOFF/
// FATAL just as the stop request was accepted.
func (p *Process) ensureStopped() {
	p.lock.Lock()
	from := p.state
	if from == STOPPED {
		p.lock.Unlock()
		return
	}
	p.state = STOPPED
	p.stopTime = time.Now()
	p.pid = 0
	p.exitCode = 0
	p.hasExit = false
	p.cmd = nil
	snap := p.takeSnapshot(from)
	p.lock.Unlock()
	p.emitStateEvent(STOPPED, snap)
}

func channelClosed(ch chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func waitChannel(ch chan struct{}, d time.Duration) bool {
	if ch == nil {
		return true
	}
	if d <= 0 {
		return channelClosed(ch)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func (p *Process) GetStatus() string {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.state.String()
}

func (p *Process) Stoped() bool {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.state != STARTING && p.state != RUNNING && p.state != STOPPING
}

func (p *Process) StopedByUser() bool {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.stopByUser && p.state != STARTING && p.state != RUNNING && p.state != STOPPING
}
