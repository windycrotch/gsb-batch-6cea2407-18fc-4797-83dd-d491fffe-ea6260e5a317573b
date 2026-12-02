package gobatch

import (
	"context"
	"fmt"
	"github.com/chararch/gobatch/status"
	"github.com/chararch/gobatch/util"
	"github.com/pkg/errors"
	"time"
)
// Global registry to store all registered jobs
var jobRegistry = make(map[string]Job)

// Register registers a job to the gobatch framework.
// Returns an error if a job with the same name already exists.
func Register(job Job) error {
	if _, ok := jobRegistry[job.Name()]; ok {
		return fmt.Errorf("job with name:%v has already been registered", job.Name())
	}
	jobRegistry[job.Name()] = job
	return nil
}

// Unregister removes a job from the gobatch framework
func Unregister(job Job) {
	delete(jobRegistry, job.Name())
}

// Start initiates a job execution synchronously with the given job name and parameters.
// Returns the job execution ID and any error encountered.
func Start(ctx context.Context, jobName string, params string) (int64, error) {
	return doStart(ctx, jobName, params, false)
}

// StartAsync initiates a job execution asynchronously with the given job name and parameters.
// Returns the job execution ID immediately without waiting for completion.
func StartAsync(ctx context.Context, jobName string, params string) (int64, error) {
	return doStart(ctx, jobName, params, true)
}

func doStart(ctx context.Context, jobName string, params string, async bool) (int64, error) {
	if job, ok := jobRegistry[jobName]; ok {
		jobParams, err := parseJobParams(params)
		if err != nil {
			logger.Error(ctx, "parse job params error, jobName:%v, params:%v, err:%v", jobName, params, err)
			return -1, err
		}
		jobInstance, err := findJobInstance(jobName, jobParams)
		if err != nil {
			logger.Error(ctx, "find JobInstance error, jobName:%v, params:%v, err:%v", jobName, params, err)
			return -1, err
		}
		if jobInstance == nil {
			jobInstance, err = createJobInstance(jobName, jobParams)
			if err != nil {
				logger.Error(ctx, "find JobInstance error, jobName:%v, params:%v, err:%v", jobName, params, err)
				return -1, err
			}
		}
		jobExecution, err := findLastJobExecutionByInstance(jobInstance)
		if err != nil {
			logger.Error(ctx, "find last JobExecution error, jobName:%v, jobInstanceId:%v, err:%v", jobName, jobInstance.JobInstanceId, err)
			return -1, err
		}
		if jobExecution != nil {
			lastExecution := jobExecution
			jobStatus := lastExecution.JobStatus
			//Serialize restart against a still-finishing previous execution.
			//STOPPING is included on purpose: restart must wait until the old
			//run has converged to STOPPED, otherwise two executions could own
			//the same step context and overwrite each other's counters.
			if jobStatus == status.STARTING || jobStatus == status.STARTED || jobStatus == status.STOPPING || jobStatus == status.UNKNOWN {
				logger.Error(ctx, "the job is in executing or exit from last execution abnormally, can not restart, jobName:%v, status:%v", jobName, jobStatus)
				return -1, errors.Errorf("the job is in executing or exit from last execution abnormally, can not restart, jobName:%v, status:%v", jobName, jobStatus)
			}
			//find step executions & check step execution status
			stepExecutions, err := findStepExecutionsByJobExecution(lastExecution.JobExecutionId)
			if err != nil {
				logger.Error(ctx, "find last StepExecution error, jobName:%v, jobExecutionId:%v, err:%v", jobName, lastExecution.JobExecutionId, err)
				return -1, err
			}
			for _, stepExecution := range stepExecutions {
				if stepExecution.StepStatus == status.UNKNOWN {
					logger.Error(ctx, "can not restart a job that has step with unknown status, job:%v step:%v", jobName, stepExecution.StepName)
					return -1, errors.Errorf("can not restart a job that has step with unknown status, job:%v step:%v", jobName, stepExecution.StepName)
				}
				//Defensive: no step of the previous run may still be active,
				//otherwise the new execution could resume a position that the
				//old one is still writing.
				if stepExecution.StepStatus.IsRunning() {
					logger.Error(ctx, "can not restart a job that has a step still in progress, job:%v step:%v status:%v", jobName, stepExecution.StepName, stepExecution.StepStatus)
					return -1, errors.Errorf("can not restart a job that has a step still in progress, job:%v step:%v status:%v", jobName, stepExecution.StepName, stepExecution.StepStatus)
				}
			}
		}
		//new
		execution := &JobExecution{
			JobInstanceId:  jobInstance.JobInstanceId,
			JobName:        jobName,
			JobParams:      jobParams,
			JobStatus:      status.STARTING,
			StepExecutions: make([]*StepExecution, 0),
			JobContext:     NewBatchContext(),
			CreateTime:     time.Now(),
		}
		err = saveJobExecution(execution)
		if err != nil {
			logger.Error(ctx, "save job execution failed, jobName:%v, JobExecution:%+v, err:%v", jobName, execution, err)
			return -1, err
		}
		future := jobPool.Submit(ctx, func() (interface{}, error) {
			er := job.Start(ctx, execution)
			return nil, er
		})
		logger.Info(ctx, "job started, jobName:%v, jobExecutionId:%v", jobName, execution.JobExecutionId)
		if async {
			return execution.JobExecutionId, nil
		} else {
			if _, er := future.Get(); er != nil {
				return execution.JobExecutionId, er
			} else {
				return execution.JobExecutionId, nil
			}
		}
	} else {
		logger.Error(ctx, "can not find job with name:%v", jobName)
		return -1, errors.Errorf("can not find job with name:%v", jobName)
	}
}

// Parses job parameters from a JSON string into a map
func parseJobParams(params string) (map[string]interface{}, error) {
	ret := make(map[string]interface{})
	if len(params) == 0 {
		return ret, nil
	}
	err := util.ParseJson(params, &ret)
	if err != nil {
		return nil, err
	}
	return ret, nil
}

// Stop terminates a running job identified by either job name or execution ID.
// A stop is only accepted when the target execution is actually running
// (STARTING/STARTED). Stopping an already finished job (STOPPED/COMPLETED/
// FAILED/UNKNOWN), repeating a stop while it is STOPPING, or stopping a job
// that has never run returns an explicit error instead of silently
// succeeding.
func Stop(ctx context.Context, jobId interface{}) error {
	switch id := jobId.(type) {
	case string:
		job, ok := jobRegistry[id]
		if !ok {
			logger.Error(ctx, "can not find job with name:%v", id)
			return errors.Errorf("can not find job with name:%v", id)
		}
		//find executions by jobName, then stop
		jobInstance, err := findLastJobInstanceByName(job.Name())
		if err != nil {
			logger.Error(ctx, "find last JobInstance error, jobName:%v, err:%v", job.Name(), err)
			return err
		}
		if jobInstance == nil {
			logger.Error(ctx, "there is no job instance with name:%v to stop", id)
			return errors.Errorf("there is no job instance with name:%v to stop", id)
		}
		execution, err := findLastJobExecutionByInstance(jobInstance)
		if err != nil {
			logger.Error(ctx, "find last JobExecution error, jobName:%v, jobInstanceId:%v, err:%v", job.Name(), jobInstance.JobInstanceId, err)
			return err
		}
		if execution == nil {
			logger.Error(ctx, "there is no job execution with name:%v to stop", id)
			return errors.Errorf("there is no job execution with name:%v to stop", id)
		}
		if !execution.JobStatus.IsStoppable() {
			logger.Error(ctx, "job execution is not running, can not stop, jobName:%v, jobExecutionId:%v, status:%v", id, execution.JobExecutionId, execution.JobStatus)
			return errors.Errorf("job execution is not running and can not be stopped, jobName:%v, jobExecutionId:%v, status:%v", id, execution.JobExecutionId, execution.JobStatus)
		}
		logger.Info(ctx, "job will be stopped, jobName:%v, jobExecutionId:%v", job.Name(), execution.JobExecutionId)
		return toStdError(job.Stop(ctx, execution))
	case int64:
		//find executions by execution id, if found then stop
		execution, err := findJobExecution(id)
		if err != nil {
			logger.Error(ctx, "find JobExecution by jobExecutionId error, jobExecutionId:%v, err:%v", id, err)
			return err
		}
		if execution == nil {
			logger.Error(ctx, "can not find job execution with execution id:%v", id)
			return errors.Errorf("can not find job execution with execution id:%v", id)
		}
		if !execution.JobStatus.IsStoppable() {
			logger.Error(ctx, "job execution is not running, can not stop, jobExecutionId:%v, status:%v", id, execution.JobStatus)
			return errors.Errorf("job execution is not running and can not be stopped, jobExecutionId:%v, status:%v", id, execution.JobStatus)
		}
		job, ok := jobRegistry[execution.JobName]
		if !ok {
			logger.Error(ctx, "can not find job with name:%v", execution.JobName)
			return errors.Errorf("can not find job with name:%v", execution.JobName)
		}
		return toStdError(job.Stop(ctx, execution))
	}
	logger.Error(ctx, "job identifier:%v is either job name or job execution id", jobId)
	return errors.Errorf("job identifier:%v is either job name or job execution id", jobId)
}

//toStdError converts a BatchError returned by the internals into a plain
//error for the public API while preserving its message.
func toStdError(be BatchError) error {
	if be == nil {
		return nil
	}
	return errors.New(be.Error())
}

// Restart reinitializes a previously executed job identified by job name or execution ID.
// The job will be executed synchronously.
func Restart(ctx context.Context, jobId interface{}) (int64, error) {
	return doRestart(ctx, jobId, false)
}

// RestartAsync reinitializes a previously executed job identified by job name or execution ID.
// The job will be executed asynchronously and returns immediately.
func RestartAsync(ctx context.Context, jobId interface{}) (int64, error) {
	return doRestart(ctx, jobId, true)
}

func doRestart(ctx context.Context, jobId interface{}, async bool) (int64, error) {
	//find executions, ensure no running instance and then start
	switch id := jobId.(type) {
	case string:
		if job, ok := jobRegistry[id]; ok {
			//find executions by jobName, if count==1 then stop
			jobInstance, err := findLastJobInstanceByName(job.Name())
			if err != nil {
				logger.Error(ctx, "find last JobInstance error, jobName:%v, err:%v", job.Name(), err)
				return -1, err
			}
			if jobInstance != nil {
				return doStart(ctx, job.Name(), jobInstance.JobParams, async)
			} else {
				return doStart(ctx, job.Name(), "", async)
			}
		}
		logger.Error(ctx, "can not find job with name:%v", id)
		return -1, errors.Errorf("can not find job with name:%v", id)
	case int64:
		//find executions by execution id, then start
		execution, err := findJobExecution(id)
		if err != nil {
			logger.Error(ctx, "find JobExecution by jobExecutionId error, jobExecutionId:%v, err:%v", id, err)
			return -1, err
		}
		if execution == nil {
			logger.Error(ctx, "can not find job execution with execution id:%v", id)
			return -1, errors.Errorf("can not find job execution with execution id:%v", id)
		}
		if job, ok := jobRegistry[execution.JobName]; ok {
			params, _ := util.JsonString(execution.JobParams)
			return doStart(ctx, job.Name(), params, async)
		}
		logger.Error(ctx, "can not find job with name:%v", execution.JobName)
		return -1, errors.Errorf("can not find job with name:%v", execution.JobName)
	}
	logger.Error(ctx, "job identifier:%v is either job name or job execution id", jobId)
	return -1, errors.Errorf("job identifier:%v is either job name or job execution id", jobId)
}
