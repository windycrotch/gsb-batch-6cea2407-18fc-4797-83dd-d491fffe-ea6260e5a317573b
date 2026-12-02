package gobatch

import (
	"context"
	"github.com/chararch/gobatch/status"
	"reflect"
	"runtime/debug"
	"time"
)

//Job job interface used by GoBatch
type Job interface {
	Name() string
	Start(ctx context.Context, execution *JobExecution) BatchError
	Stop(ctx context.Context, execution *JobExecution) BatchError
	GetSteps() []Step
}

type simpleJob struct {
	name      string
	steps     []Step
	listeners []JobListener
}

func newSimpleJob(name string, steps []Step, listeners []JobListener) *simpleJob {
	return &simpleJob{
		name:      name,
		steps:     steps,
		listeners: listeners,
	}
}

func (job *simpleJob) Name() string {
	return job.name
}

func (job *simpleJob) Start(ctx context.Context, execution *JobExecution) (err BatchError) {
	defer func() {
		if er := recover(); er != nil {
			logger.Error(ctx, "panic in job executing, jobName:%v, jobExecutionId:%v, err:%v, stack:%v", job.name, execution.JobExecutionId, er, string(debug.Stack()))
			execution.JobStatus = status.FAILED
			execution.FailError = NewBatchError(ErrCodeGeneral, "panic in job execution", er)
			execution.EndTime = time.Now()
		}
		if err != nil {
			execution.JobStatus = status.FAILED
			execution.FailError = err
			execution.EndTime = time.Now()
		}
		if e := saveJobExecution(execution); e != nil {
			//A rejected transition usually means a concurrent stop request
			//already converged (or is converging) this execution; re-read the
			//durable state and make sure it ends at STOPPED rather than
			//leaving it dangling in STOPPING.
			if e.Code() == ErrCodeIllegalState {
				if cErr := convergeStoppedJob(execution); cErr != nil {
					logger.Error(ctx, "converge stopped job execution failed, jobName:%v, JobExecution:%+v, err:%v", job.name, execution, cErr)
				}
			} else {
				logger.Error(ctx, "save job execution failed, jobName:%v, JobExecution:%+v, err:%v", job.name, execution, e)
			}
		}
	}()
	logger.Info(ctx, "start running job, jobName:%v, jobExecutionId:%v", job.name, execution.JobExecutionId)
	for _, listener := range job.listeners {
		err = listener.BeforeJob(execution)
		if err != nil {
			logger.Error(ctx, "job listener execute err, jobName:%v, jobExecutionId:%+v, listener:%v, err:%v", job.name, execution.JobExecutionId, reflect.TypeOf(listener).String(), err)
			execution.JobStatus = status.FAILED
			execution.FailError = err
			execution.EndTime = time.Now()
			return nil
		}
	}
	execution.JobStatus = status.STARTED
	execution.StartTime = time.Now()
	if err = saveJobExecution(execution); err != nil {
		logger.Error(ctx, "save job execution failed, jobName:%v, JobExecution:%+v, err:%v", job.name, execution, err)
		return err
	}
	jobStatus := status.COMPLETED
	for _, step := range job.steps {
		e := execStep(ctx, step, execution)
		if e != nil {
			logger.Error(ctx, "execute step failed, jobExecutionId:%v, step:%v, err:%v", execution.JobExecutionId, step.Name(), e)
			if e.Code() == ErrCodeStop {
				jobStatus = status.STOPPED
			} else {
				jobStatus = status.FAILED
			}
			break
		}
		if execution.JobStatus == status.FAILED || execution.JobStatus == status.UNKNOWN {
			jobStatus = execution.JobStatus
			break
		}
	}
	execution.JobStatus = jobStatus
	execution.EndTime = time.Now()
	//Explicitly converge the stop chain: once a stop was accepted the durable
	//job row must finish as STOPPED, even if an in-flight step save raced with
	//the stop request.
	if jobStatus == status.STOPPED {
		if e := convergeStoppedJob(execution); e != nil {
			logger.Error(ctx, "converge stopped job execution failed, jobName:%v, jobExecutionId:%v, err:%v", job.name, execution.JobExecutionId, e)
		}
	}
	for _, listener := range job.listeners {
		err = listener.AfterJob(execution)
		if err != nil {
			logger.Error(ctx, "job listener execute err, jobName:%v, jobExecutionId:%+v, listener:%v, err:%v", job.name, execution.JobExecutionId, reflect.TypeOf(listener).String(), err)
			execution.JobStatus = status.FAILED
			execution.FailError = err
			execution.EndTime = time.Now()
			break
		}
	}
	logger.Info(ctx, "finish job execution, jobName:%v, jobExecutionId:%v, jobStatus:%v", job.name, execution.JobExecutionId, execution.JobStatus)
	return nil
}

//convergeStoppedJob drives a job execution whose stop was requested
//(STOPPING) to its final STOPPED state. If the row is already STOPPED it is
//a no-op; any other terminal state is left untouched.
func convergeStoppedJob(execution *JobExecution) BatchError {
	storeExecution, err := findJobExecution(execution.JobExecutionId)
	if err != nil {
		return err
	}
	if storeExecution == nil {
		return NewBatchError(ErrCodeDbFail, "job execution no longer exists, job_execution_id:%v", execution.JobExecutionId)
	}
	if storeExecution.JobStatus == status.STOPPED {
		execution.JobStatus = status.STOPPED
		execution.Version = storeExecution.Version
		return nil
	}
	if storeExecution.JobStatus == status.STOPPING || storeExecution.JobStatus == status.STARTING || storeExecution.JobStatus == status.STARTED {
		if e := markJobStopped(execution); e != nil {
			return e
		}
	}
	return nil
}

func execStep(ctx context.Context, step Step, execution *JobExecution) (err BatchError) {
	defer func() {
		if err != nil && err.Code() != ErrCodeStop {
			logger.Error(ctx, "error in step executing, jobExecutionId:%v, stepName:%v, err:%v", execution.JobExecutionId, step.Name(), err)
		}
	}()
	lastStepExecution, er := findLastStepExecution(execution.JobInstanceId, step.Name())
	if er != nil {
		err = er
		logger.Error(ctx, "find last StepExecution failed, jobExecutionId:%v, stepName:%v, err:%v", execution.JobExecutionId, step.Name(), er)
		return er
	}
	if lastStepExecution != nil && lastStepExecution.StepStatus == status.COMPLETED {
		logger.Info(ctx, "skip completed step, jobExecutionId:%v, stepName:%v", execution.JobExecutionId, step.Name())
		return nil
	}
	if lastStepExecution != nil && (lastStepExecution.StepStatus == status.STARTING || lastStepExecution.StepStatus == status.STARTED || lastStepExecution.StepStatus == status.STOPPING) {
		logger.Error(ctx, "last StepExecution is in progress, jobExecutionId:%v, stepName:%v", execution.JobExecutionId, step.Name())
		return NewBatchError(ErrCodeConcurrency, "last StepExecution of the Step:%v is in progress", step.Name())
	}
	stepExecution := &StepExecution{
		StepName:             step.Name(),
		StepStatus:           status.STARTING,
		StepContext:          NewBatchContext(),
		StepExecutionContext: NewBatchContext(),
		JobExecution:         execution,
		CreateTime:           time.Now(),
	}
	if lastStepExecution != nil {
		//Resume from the last committed position. The shared step context
		//holds e.g. the reader key list, while the execution context holds the
		//current index; both are carried over verbatim.
		stepExecution.StepContext.Merge(lastStepExecution.StepContext)
		stepExecution.StepContextId = lastStepExecution.StepContextId
		stepExecution.StepExecutionContext.Merge(lastStepExecution.StepExecutionContext)
		//Continue the committed counters instead of restarting from zero, so
		//the cumulative read/write/filter/commit counts stay consistent with
		//the data range already processed before the interruption.
		stepExecution.ReadCount = lastStepExecution.ReadCount
		stepExecution.WriteCount = lastStepExecution.WriteCount
		stepExecution.FilterCount = lastStepExecution.FilterCount
		stepExecution.CommitCount = lastStepExecution.CommitCount
		stepExecution.ReadSkipCount = lastStepExecution.ReadSkipCount
		stepExecution.WriteSkipCount = lastStepExecution.WriteSkipCount
		stepExecution.ProcessSkipCount = lastStepExecution.ProcessSkipCount
		stepExecution.RollbackCount = lastStepExecution.RollbackCount
	}
	e := saveStepExecution(ctx, stepExecution)
	if e != nil {
		logger.Error(ctx, "save step execution failed, jobExecutionId:%v, stepName:%v, err:%v", execution.JobExecutionId, step.Name(), e)
		err = e
		return err
	}
	execution.AddStepExecution(stepExecution)
	err = step.Exec(ctx, stepExecution)
	//A step can converge to STOPPED internally (the chunk loop observes the
	//stop marker on its next save) and return a nil error, so the status has
	//to be checked explicitly. Either way, the stop must propagate to the job
	//loop: remaining steps must not run, and the job ends STOPPED.
	if (err != nil && err.Code() == ErrCodeStop) || stepExecution.StepStatus == status.STOPPED {
		stepExecution.StepStatus = status.STOPPED
		stepExecution.EndTime = time.Now()
		execution.JobStatus = status.STOPPED
		if e = saveStepExecution(ctx, stepExecution); e != nil {
			//A rejected write means the durable row is already in a terminal
			//stop state; that is the convergent outcome we want.
			if e.Code() != ErrCodeIllegalState {
				logger.Error(ctx, "save stopped step execution failed, jobExecutionId:%v, stepName:%v, err:%v", execution.JobExecutionId, step.Name(), e)
				err = e
				return err
			}
		}
		return NewBatchError(ErrCodeStop, "the job is stopped while running step:%v", step.Name())
	}
	if err != nil || (stepExecution.StepStatus != status.COMPLETED) {
		logger.Error(ctx, "step executing failed, jobExecutionId:%v, stepName:%v, stepStatus:%v, err:%v", execution.JobExecutionId, step.Name(), stepExecution.StepStatus, err)
		if stepExecution.StepStatus != status.FAILED && stepExecution.StepStatus != status.UNKNOWN {
			stepExecution.StepStatus = status.FAILED
			stepExecution.FailError = err
		}
		stepExecution.EndTime = time.Now()
		execution.JobStatus = stepExecution.StepStatus
		execution.FailError = err
		execution.EndTime = time.Now()
		e = saveStepExecution(ctx, stepExecution)
		if e != nil {
			logger.Error(ctx, "save step execution failed, jobExecutionId:%v, stepName:%v, err:%v", execution.JobExecutionId, step.Name(), e)
			err = e
			return err
		}
	}
	return nil
}

func (job *simpleJob) Stop(ctx context.Context, execution *JobExecution) BatchError {
	logger.Info(ctx, "stop job, jobName:%v, jobExecutionId:%v, jobStatus:%v", job.name, execution.JobExecutionId, execution.JobStatus)
	//Atomic, state-guarded transition: repeated stops or stops of a job that
	//has ended / never ran return an explicit error instead of silently
	//overwriting a terminal status.
	return requestJobStop(execution)
}

func (job *simpleJob) GetSteps() []Step {
	return job.steps
}
