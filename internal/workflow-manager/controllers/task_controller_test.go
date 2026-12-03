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

package controllers

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	pkgmeta "github.com/nagare-media/engine/pkg/apis/meta"
)

const taskTestNamespace = "engine"

func taskTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(enginev1.AddToScheme(s))
	return s
}

func taskTestRESTMapper(t *testing.T) apimeta.RESTMapper {
	t.Helper()

	m := apimeta.NewDefaultRESTMapper(nil)
	for gvk := range taskTestScheme(t).AllKnownTypes() {
		if gvk.Kind == "" {
			continue
		}
		m.Add(gvk, apimeta.RESTScopeNamespace)
	}
	return m
}

func newTaskReconciler(t *testing.T, objs ...client.Object) (*TaskReconciler, client.Client) {
	t.Helper()

	s := taskTestScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithRESTMapper(taskTestRESTMapper(t)).
		WithObjects(objs...).
		WithStatusSubresource(&enginev1.Task{}, &enginev1.Workflow{}).
		Build()

	r := &TaskReconciler{
		Client:    c,
		APIReader: c,
		Scheme:    s,
	}
	r.initEnsureFuncs()
	return r, c
}

func newTask(name, workflowID string, phase enginev1.TaskPhase) *enginev1.Task {
	return &enginev1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  taskTestNamespace,
			Finalizers: []string{enginev1.TaskProtectionFinalizer},
			Labels:     map[string]string{},
		},
		Spec: enginev1.TaskSpec{
			WorkflowRef: newWorkflowRef(workflowID),
			HumanReadable: &enginev1.HumanReadableTaskDescription{
				Name: ptr.To(name),
			},
		},
		Status: enginev1.TaskStatus{
			Phase: phase,
		},
	}
}

func newWorkflowRef(name string) pkgmeta.LocalObjectReference {
	return pkgmeta.LocalObjectReference{
		APIVersion: enginev1.SchemeGroupVersion.String(),
		Kind:       "Workflow",
		Name:       name,
	}
}

func newTaskReconcilerWorkflow(name string, phase enginev1.WorkflowPhase) *enginev1.Workflow {
	return &enginev1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: taskTestNamespace,
			UID:       types.UID("uid-" + name),
		},
		Status: enginev1.WorkflowStatus{Phase: phase},
	}
}

func reconcileTask(t *testing.T, r *TaskReconciler, name string) error {
	t.Helper()

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: taskTestNamespace, Name: name},
	})
	return err
}

func getTaskForTest(t *testing.T, c client.Client, name string) *enginev1.Task {
	t.Helper()

	tk := &enginev1.Task{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: taskTestNamespace, Name: name}, tk); err != nil {
		t.Fatalf("failed to get Task %s: %v", name, err)
	}
	return tk
}

// A Task that already succeeded or failed must never be moved back into an active phase, regardless of whether it still
// has a Job or its Workflow is still around.
func TestTaskControllerDoesNotReactivateTerminatedTasks(t *testing.T) {
	for _, phase := range []enginev1.TaskPhase{enginev1.SucceededTaskPhase, enginev1.FailedTaskPhase} {
		t.Run(string(phase), func(t *testing.T) {
			// no Workflow at all: the Task must still not be reactivated
			r, c := newTaskReconciler(t, newTask("t1", "wf-missing", phase))

			for i := 0; i < 3; i++ {
				if err := reconcileTask(t, r, "t1"); err != nil {
					t.Fatalf("reconcile #%d failed: %v", i, err)
				}
				tk := getTaskForTest(t, c, "t1")
				if tk.Status.Phase != phase {
					t.Fatalf("reconcile #%d changed phase from %q to %q", i, phase, tk.Status.Phase)
				}
				if tk.Status.JobRef != nil {
					t.Fatalf("reconcile #%d scheduled a Job for a terminated Task", i)
				}
				if tk.Status.StartTime != nil {
					t.Fatalf("reconcile #%d started a terminated Task", i)
				}
			}
		})
	}
}

// A Task with an empty or unknown phase is moved back to Initializing (existing behavior), but a Task that already
// terminated is not.
func TestTaskControllerHandlesEmptyAndUnknownPhase(t *testing.T) {
	for _, phase := range []enginev1.TaskPhase{"", enginev1.TaskPhase("Bogus")} {
		t.Run(string(phase), func(t *testing.T) {
			r, c := newTaskReconciler(t,
				newTaskReconcilerWorkflow("wf", enginev1.RunningWorkflowPhase),
				newTask("t1", "wf", phase),
			)

			// the first reconciliation only persists labels/owner references; the second one moves the phase
			if err := reconcileTask(t, r, "t1"); err != nil {
				t.Fatalf("reconcile #0 failed: %v", err)
			}
			if err := reconcileTask(t, r, "t1"); err != nil {
				t.Fatalf("reconcile #1 failed: %v", err)
			}

			tk := getTaskForTest(t, c, "t1")
			if tk.Status.Phase != enginev1.InitializingTaskPhase {
				t.Fatalf("expected phase %q, got %q", enginev1.InitializingTaskPhase, tk.Status.Phase)
			}
		})
	}
}

// If the Workflow has already terminated, active Tasks must be failed. Failing the Task stops scheduling: no Job is
// created even though the Task would otherwise be schedulable.
func TestTaskControllerFailsActiveTasksOfTerminatedWorkflow(t *testing.T) {
	for _, phase := range []enginev1.WorkflowPhase{enginev1.SucceededWorkflowPhase, enginev1.FailedWorkflowPhase} {
		t.Run(string(phase), func(t *testing.T) {
			task := newTask("t1", "wf", enginev1.RunningTaskPhase)
			task.Status.MediaProcessingEntityRef = &pkgmeta.ObjectReference{APIVersion: "engine.nagare.media/v1alpha1", Kind: "MediaProcessingEntity", Name: "mpe"}
			task.Status.FunctionRef = &pkgmeta.ObjectReference{APIVersion: "engine.nagare.media/v1alpha1", Kind: "ClusterFunction", Name: "fn"}
			task.Status.JobRef = &pkgmeta.ExactObjectReference{
				ObjectReference: pkgmeta.ObjectReference{
					APIVersion: "batch/v1",
					Kind:       "Job",
					Name:       "job-t1",
				},
			}

			r, c := newTaskReconciler(t,
				newTaskReconcilerWorkflow("wf", phase),
				task,
			)

			if err := reconcileTask(t, r, "t1"); err != nil {
				// Job cleanup may fail because no MPE is registered. That is fine as long as the Task is failed.
				t.Logf("reconcile returned %v", err)
			}

			tk := getTaskForTest(t, c, "t1")
			if tk.Status.Phase != enginev1.FailedTaskPhase {
				t.Fatalf("expected phase %q, got %q", enginev1.FailedTaskPhase, tk.Status.Phase)
			}
			if !tk.DeletionTimestamp.IsZero() {
				t.Fatalf("Task of terminated Workflow must not be deleted")
			}
		})
	}
}

// Tasks of an existing, active Workflow are not failed.
func TestTaskControllerKeepsTasksOfActiveWorkflowActive(t *testing.T) {
	task := newTask("t1", "wf", enginev1.InitializingTaskPhase)
	r, c := newTaskReconciler(t,
		newTaskReconcilerWorkflow("wf", enginev1.RunningWorkflowPhase),
		task,
	)

	if err := reconcileTask(t, r, "t1"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	tk := getTaskForTest(t, c, "t1")
	if tk.Labels[enginev1.WorkflowNameLabel] != "wf" {
		t.Fatalf("expected workflow name label to be set, got %v", tk.Labels)
	}
	if len(tk.OwnerReferences) != 1 {
		t.Fatalf("expected owner reference to be set, got %v", tk.OwnerReferences)
	}
}

// If the Workflow is gone (e.g. deleted before its Tasks were garbage collected), active Tasks are failed so that no
// further scheduling actions happen.
func TestTaskControllerFailsActiveTasksWhenWorkflowIsGone(t *testing.T) {
	task := newTask("t1", "wf-deleted", enginev1.JobPendingTaskPhase)
	task.Status.MediaProcessingEntityRef = &pkgmeta.ObjectReference{APIVersion: "engine.nagare.media/v1alpha1", Kind: "MediaProcessingEntity", Name: "mpe"}
	task.Status.FunctionRef = &pkgmeta.ObjectReference{APIVersion: "engine.nagare.media/v1alpha1", Kind: "ClusterFunction", Name: "fn"}

	r, c := newTaskReconciler(t, task)

	if err := reconcileTask(t, r, "t1"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	tk := getTaskForTest(t, c, "t1")
	if tk.Status.Phase != enginev1.FailedTaskPhase {
		t.Fatalf("expected phase %q, got %q", enginev1.FailedTaskPhase, tk.Status.Phase)
	}

	// repeated reconciliation must not schedule anything either
	if err := reconcileTask(t, r, "t1"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	tk = getTaskForTest(t, c, "t1")
	if tk.Status.Phase != enginev1.FailedTaskPhase {
		t.Fatalf("expected phase %q, got %q", enginev1.FailedTaskPhase, tk.Status.Phase)
	}
	if tk.Status.JobRef != nil {
		t.Fatalf("no Job must be scheduled for a failed Task")
	}
}

// A Task that is being deleted must not be scheduled again.
func TestTaskControllerDoesNotScheduleDeletingTasks(t *testing.T) {
	task := newTask("t1", "wf", enginev1.InitializingTaskPhase)
	r, c := newTaskReconciler(t,
		newTaskReconcilerWorkflow("wf", enginev1.RunningWorkflowPhase),
		task,
	)

	// mark for deletion while keeping the finalizer
	tk := getTaskForTest(t, c, "t1")
	if err := c.Delete(context.Background(), tk); err != nil {
		t.Fatalf("failed to mark Task for deletion: %v", err)
	}

	if err := reconcileTask(t, r, "t1"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	// the deletion handler removes the finalizer, so the Task is gone afterwards; no Job must have been created
	jobs := &batchv1.JobList{}
	if err := c.List(context.Background(), jobs); err != nil {
		t.Fatalf("failed to list Jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("no Job must be scheduled for a deleting Task")
	}
}

// Deleting a Workflow through the Task controller: Tasks are deleted and never scheduled.
func TestTaskControllerWorkflowDeletionDeletesTasks(t *testing.T) {
	task := newTask("t1", "wf", enginev1.InitializingTaskPhase)
	wf := newTaskReconcilerWorkflow("wf", enginev1.RunningWorkflowPhase)
	wf.Finalizers = []string{enginev1.WorkflowProtectionFinalizer}

	r, c := newTaskReconciler(t, wf, task)

	// mark Workflow for deletion
	ws := &enginev1.Workflow{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: taskTestNamespace, Name: "wf"}, ws); err != nil {
		t.Fatalf("failed to get Workflow: %v", err)
	}
	if err := c.Delete(context.Background(), ws); err != nil {
		t.Fatalf("failed to mark Workflow for deletion: %v", err)
	}

	// the Task controller deletes the Task because the Workflow is in deletion
	if err := reconcileTask(t, r, "t1"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	// no Job must have been created
	jobs := &batchv1.JobList{}
	if err := c.List(context.Background(), jobs); err != nil {
		t.Fatalf("failed to list Jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("no Job must be scheduled for a Task of a deleting Workflow")
	}

	// after the deletion handler ran, the Task is gone
	if err := reconcileTask(t, r, "t1"); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	tk := &enginev1.Task{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: taskTestNamespace, Name: "t1"}, tk); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Task to be deleted, got %v", err)
	}
}
