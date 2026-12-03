/*
Copyright 2022-2025 The nagare media authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package svc

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	"github.com/nagare-media/engine/internal/pkg/apis/utils"
	nbmpconvv2 "github.com/nagare-media/engine/internal/pkg/nbmpconv/v2"
	"github.com/nagare-media/engine/pkg/maps"
	"github.com/nagare-media/engine/pkg/nbmp"
	nbmpsvcv2 "github.com/nagare-media/engine/pkg/nbmp/svc/v2"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

// +kubebuilder:rbac:groups=engine.nagare.media,resources=tasks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=engine.nagare.media,resources=workflows,verbs=get;list;watch;create;update;patch;delete

const (
	// Number of attempts to resolve write conflicts (e.g. concurrent Workflow updates).
	writeConflictRetries = 5

	// Number of lock shards used to serialize concurrent requests for the same workflow. Sharding bounds memory usage
	// independent of the number of workflows.
	lockShards = 64
)

type workflowService struct {
	cfg *enginev1.GatewayNBMPWorkflowServiceConfig
	k8s client.Client

	// Serializes concurrent requests for the same workflow. Multiple requests for different workflows can still be
	// processed concurrently. Note that this is only an in-process optimization: correctness must not depend on it, since
	// multiple gateway instances may target the same cluster.
	locks [lockShards]sync.Mutex
}

var _ nbmpsvcv2.WorkflowService = &workflowService{}

func NewWorkflowService(cfg *enginev1.GatewayNBMPWorkflowServiceConfig, k8sClient client.Client) *workflowService {
	return &workflowService{
		cfg: cfg,
		k8s: k8sClient,
	}
}

func (s *workflowService) lockWorkflow(id string) func() {
	mtx := &s.locks[fnv32a(id)%lockShards]
	mtx.Lock()
	return mtx.Unlock
}

func fnv32a(s string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

func (s *workflowService) Create(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("create workflow")

	defer s.lockWorkflow(wf.General.ID)()

	// Create is implemented as an idempotent upsert: if the same description is submitted again (e.g. after a partially
	// failed request), the existing resources are adopted and converged instead of failing or creating duplicates.
	return s.apply(ctx, wf, true)
}

func (s *workflowService) Update(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("update workflow")

	defer s.lockWorkflow(wf.General.ID)()

	return s.apply(ctx, wf, false)
}

func (s *workflowService) Delete(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("delete workflow")

	defer s.lockWorkflow(wf.General.ID)()

	// Delete Tasks explicitly. We cannot rely on garbage collection through owner references here: Tasks only get their
	// owner reference once the Task controller has reconciled them, and Tasks are protected by finalizers. Deleting them
	// here ensures that no scheduling action can be triggered for them after the Workflow is gone.
	tsks, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}

	deletedTasks := 0
	for i := range tsks {
		t := &tsks[i]
		if utils.IsInDeletion(t) {
			continue
		}
		if err := s.k8s.Delete(ctx, t); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		deletedTasks++
	}

	// delete Workflow
	w := &enginev1.Workflow{}
	err = s.k8s.Get(ctx, client.ObjectKey{Name: wf.General.ID}, w)
	switch {
	case apierrors.IsNotFound(err):
		// Workflow is already gone. Report NotFound unless there were Tasks to clean up (e.g. left over by a previous
		// partial deletion).
		if deletedTasks == 0 {
			return err
		}
		return nil

	case err != nil:
		return err
	}

	if err := s.k8s.Delete(ctx, w); err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	return nil
}

func (s *workflowService) Retrieve(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("retrieve workflow")

	// retrieve Kubernetes resources
	w := enginev1.Workflow{}
	err := s.k8s.Get(ctx, client.ObjectKey{Name: wf.General.ID}, &w)
	if err != nil {
		return err
	}

	tsks, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}

	// Tasks that are in deletion are logically no longer part of the Workflow. Reporting them would expose residual
	// Tasks that are not part of the submitted description (e.g. directly after an update removed them).
	liveTsks := make([]enginev1.Task, 0, len(tsks))
	for i := range tsks {
		if utils.IsInDeletion(&tsks[i]) {
			continue
		}
		liveTsks = append(liveTsks, tsks[i])
	}

	// convert to NBMP workflow description document
	wfNew := nbmpv2.Workflow{}
	convw := nbmpconvv2.NewWorkflowToWDDConverter(&w)
	if err := convw.Convert(&wfNew); err != nil {
		return err
	}

	convtsks := nbmpconvv2.NewTasksToWDDConverter(
		s.cfg.Kubernetes.GPUResourceName,
		liveTsks,
	)
	if err := convtsks.Convert(&wfNew); err != nil {
		return err
	}

	*wf = wfNew

	return nil
}

// apply converges the Kubernetes resources to the given workflow description. It either creates the Workflow (allowCreate
// == true) or requires it to exist. All steps are idempotent, so a failed call can be retried with the same description
// and will converge to the same result without creating duplicate or residual Tasks.
func (s *workflowService) apply(ctx context.Context, wf *nbmpv2.Workflow, allowCreate bool) error {
	if wf.General.ID == "" {
		return fmt.Errorf("workflow ID must not be empty")
	}

	// convert to desired Kubernetes resources
	wDesired, tsksDesired, err := s.convert(wf)
	if err != nil {
		return err
	}

	// retrieve or create the Workflow
	wCur := &enginev1.Workflow{}
	err = s.k8s.Get(ctx, client.ObjectKey{Name: wf.General.ID}, wCur)
	switch {
	case apierrors.IsNotFound(err):
		if !allowCreate {
			return err
		}
		if err := s.k8s.Create(ctx, wDesired); err != nil && !apierrors.IsAlreadyExists(err) {
			// resource could have been created concurrently, so AlreadyExists is fine and will be adopted below
			return err
		}
		if err := s.k8s.Get(ctx, client.ObjectKey{Name: wf.General.ID}, wCur); err != nil {
			return err
		}

	case err != nil:
		return err

	default:
		// Workflow already exists: converge its description while preserving status and other metadata.
		if err := s.updateWorkflow(ctx, wDesired, wCur); err != nil {
			return err
		}
	}

	// A Workflow that is being deleted must not receive new Tasks: they would be deleted immediately and the update could
	// never converge. This is reported as a retryable condition instead of silently succeeding.
	workflowDeleting := utils.IsInDeletion(wCur)

	// converge Tasks
	tsksOld, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}

	oldByName := make(map[string]*enginev1.Task, len(tsksOld))
	for i := range tsksOld {
		oldByName[tsksOld[i].Name] = &tsksOld[i]
	}

	newByName := make(map[string]*enginev1.Task, len(tsksDesired))
	for i := range tsksDesired {
		newByName[tsksDesired[i].Name] = &tsksDesired[i]
	}

	// create or update desired Tasks first, delete stale Tasks afterwards. This keeps the number of Tasks close to the
	// target during the operation and makes retries after a partial failure converge.
	newNames := sortedTaskNames(tsksDesired)
	for _, name := range newNames {
		tNew := newByName[name]
		tOld, exists := oldByName[name]

		switch {
		case !exists:
			if workflowDeleting {
				// Never create Tasks for a Workflow that is being deleted.
				return nbmp.ErrRetryLater
			}
			if err := s.createTask(ctx, tNew); err != nil {
				return err
			}

		default:
			if utils.IsInDeletion(tOld) {
				// The Task is on its way out and cannot be resurrected. Report a retryable condition to the caller.
				return nbmp.ErrRetryLater
			}
			if utils.TaskHasTerminated(tOld) {
				// Never touch Tasks that already succeeded or failed. Replacing them could wipe their status and cause
				// the Task controller to schedule them again.
				continue
			}
			if err := s.updateTask(ctx, tNew, tOld); err != nil {
				return err
			}
		}
	}

	// delete Tasks that are no longer part of the description
	oldNames := make([]string, 0, len(tsksOld))
	for i := range tsksOld {
		oldNames = append(oldNames, tsksOld[i].Name)
	}
	sort.Strings(oldNames)

	for _, name := range oldNames {
		if _, keep := newByName[name]; keep {
			continue
		}

		tOld := oldByName[name]
		if utils.IsInDeletion(tOld) {
			continue
		}
		if err := s.k8s.Delete(ctx, tOld); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	// verify convergence. Tasks that are in deletion do not count as part of the Task set anymore.
	tsksNow, err := s.listTasks(ctx, wf.General.ID)
	if err != nil {
		return err
	}

	live := make(map[string]struct{}, len(tsksNow))
	for i := range tsksNow {
		if utils.IsInDeletion(&tsksNow[i]) {
			continue
		}
		live[tsksNow[i].Name] = struct{}{}
	}

	if len(live) != len(newByName) {
		return nbmp.ErrRetryLater
	}
	for name := range newByName {
		if _, ok := live[name]; !ok {
			return nbmp.ErrRetryLater
		}
	}

	// return latest version
	return s.Retrieve(ctx, wf)
}

func (s *workflowService) convert(wf *nbmpv2.Workflow) (*enginev1.Workflow, []enginev1.Task, error) {
	w := &enginev1.Workflow{}
	convw := nbmpconvv2.NewWDDToWorkflowConverter(wf)
	if err := convw.Convert(w); err != nil {
		return nil, nil, err
	}

	tsks := []enginev1.Task{}
	convtsks := nbmpconvv2.NewWDDToTasksConverter(
		s.k8s.Scheme(),
		s.cfg.Kubernetes.GPUResourceName,
		wf,
	)
	if err := convtsks.Convert(&tsks); err != nil {
		return nil, nil, err
	}

	seen := make(map[string]struct{}, len(tsks))
	for i := range tsks {
		t := &tsks[i]
		if t.Name == "" {
			return nil, nil, fmt.Errorf("converted Task has no name")
		}
		if _, ok := seen[t.Name]; ok {
			return nil, nil, fmt.Errorf("duplicate Task '%s' in workflow description", t.Name)
		}
		seen[t.Name] = struct{}{}

		if t.Labels == nil {
			t.Labels = make(map[string]string)
		}
		s.setCommonLabels(t.Labels, wf)
	}

	return w, tsks, nil
}

func (s *workflowService) updateWorkflow(ctx context.Context, wDesired, wCur *enginev1.Workflow) error {
	for i := 0; i < writeConflictRetries; i++ {
		updated := wCur.DeepCopy()
		updated.Spec = *wDesired.Spec.DeepCopy()

		if equality.Semantic.DeepEqual(wCur.Spec, updated.Spec) {
			// nothing to do
			return nil
		}

		err := s.k8s.Update(ctx, updated)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}

		if err := s.k8s.Get(ctx, client.ObjectKey{Name: wDesired.Name}, wCur); err != nil {
			return err
		}
	}

	return apierrors.NewConflict(enginev1.SchemeGroupVersion.WithResource("workflows").GroupResource(), wDesired.Name, fmt.Errorf("failed to update Workflow after %d attempts", writeConflictRetries))
}

func (s *workflowService) createTask(ctx context.Context, tNew *enginev1.Task) error {
	err := s.k8s.Create(ctx, tNew)
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}

	// A concurrent request (or a retry after an error that occurred after the object was persisted) already created the
	// Task. Adopt it and make sure its spec matches the description.
	tCur := &enginev1.Task{}
	if err := s.k8s.Get(ctx, client.ObjectKey{Name: tNew.Name, Namespace: tNew.Namespace}, tCur); err != nil {
		return err
	}
	if tCur.Spec.WorkflowRef.Name != tNew.Spec.WorkflowRef.Name {
		// Never adopt a Task that belongs to a different Workflow.
		return apierrors.NewAlreadyExists(enginev1.SchemeGroupVersion.WithResource("tasks").GroupResource(), tNew.Name)
	}
	if utils.IsInDeletion(tCur) {
		return nbmp.ErrRetryLater
	}
	if utils.TaskHasTerminated(tCur) {
		return nil
	}

	return s.updateTask(ctx, tNew, tCur)
}

func (s *workflowService) updateTask(ctx context.Context, tDesired, tCur *enginev1.Task) error {
	key := client.ObjectKey{Name: tDesired.Name, Namespace: tDesired.Namespace}

	for i := 0; i < writeConflictRetries; i++ {
		if utils.IsInDeletion(tCur) {
			return nbmp.ErrRetryLater
		}
		if utils.TaskHasTerminated(tCur) {
			// never reactivate or overwrite terminated Tasks
			return nil
		}

		updated := tCur.DeepCopy()
		updated.Spec = *tDesired.Spec.DeepCopy()
		updated.Labels = maps.Merge(tCur.Labels, tDesired.Labels)
		if updated.Labels == nil {
			updated.Labels = make(map[string]string)
		}
		s.setCommonLabelsForWorkflow(updated.Labels, tDesired.Spec.WorkflowRef.Name)

		_, err := utils.FullPatch(ctx, s.k8s, updated, tCur)
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}

		if err := s.k8s.Get(ctx, key, tCur); err != nil {
			return err
		}
	}

	return apierrors.NewConflict(enginev1.SchemeGroupVersion.WithResource("tasks").GroupResource(), tDesired.Name, fmt.Errorf("failed to update Task after %d attempts", writeConflictRetries))
}

func (s *workflowService) listTasks(ctx context.Context, workflowID string) ([]enginev1.Task, error) {
	tsks := &enginev1.TaskList{}
	// Only the workflow name label is used here. It is set by the conversion for every Task and is stable even if a
	// previous (partially failed) operation wrote only a subset of the common labels.
	sel := client.MatchingLabels{enginev1.WorkflowNameLabel: workflowID}
	if err := s.k8s.List(ctx, tsks, sel); err != nil {
		return nil, err
	}

	res := make([]enginev1.Task, 0, len(tsks.Items))
	for _, t := range tsks.Items {
		if t.Spec.WorkflowRef.Name != "" && t.Spec.WorkflowRef.Name != workflowID {
			continue
		}
		res = append(res, t)
	}
	return res, nil
}

func sortedTaskNames(tsks []enginev1.Task) []string {
	names := make([]string, 0, len(tsks))
	for i := range tsks {
		names = append(names, tsks[i].Name)
	}
	sort.Strings(names)
	return names
}

func (s *workflowService) setCommonLabels(labels map[string]string, wf *nbmpv2.Workflow) {
	s.setCommonLabelsForWorkflow(labels, wf.General.ID)
}

func (s *workflowService) setCommonLabelsForWorkflow(labels map[string]string, workflowID string) {
	labels[enginev1.WorkflowNamespaceLabel] = s.cfg.Kubernetes.Namespace
	labels[enginev1.WorkflowNameLabel] = workflowID
}
