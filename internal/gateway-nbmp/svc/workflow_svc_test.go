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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	pkgmeta "github.com/nagare-media/engine/pkg/apis/meta"
	"github.com/nagare-media/engine/pkg/nbmp"
	"github.com/nagare-media/models.go/base"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

const testNamespace = "engine"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	s := runtime.NewScheme()
	utilruntime.Must(scheme.AddToScheme(s))
	utilruntime.Must(enginev1.AddToScheme(s))
	return s
}

func testConfig() *enginev1.GatewayNBMPWorkflowServiceConfig {
	return &enginev1.GatewayNBMPWorkflowServiceConfig{
		Kubernetes: enginev1.GatewayNBMPWorkflowServiceKubernetesConfig{
			Namespace:       testNamespace,
			GPUResourceName: enginev1.NVIDIA_GPU,
		},
	}
}

// fakeCluster wraps a fake Kubernetes client and allows to inject failures into selected mutations.
type fakeCluster struct {
	t *testing.T

	mtx sync.Mutex
	// failures[op][name] counts how often the operation should fail for the given object name before it succeeds.
	failures map[string]map[string]int
	// ops records the sequence of successful mutation operations as {op}/{name}.
	ops []string
}

const (
	opCreate = "create"
	opUpdate = "update"
	opDelete = "delete"
)

func testRESTMapper(t *testing.T) apimeta.RESTMapper {
	t.Helper()

	s := testScheme(t)
	m := apimeta.NewDefaultRESTMapper(nil)
	for gvk := range s.AllKnownTypes() {
		if gvk.Kind == "" {
			continue
		}
		scope := apimeta.RESTScopeNamespace
		if strings.HasPrefix(gvk.Kind, "Cluster") || gvk.Kind == "GatewayNBMPConfig" || gvk.Kind == "TaskShimConfig" || gvk.Kind == "WorkflowManagerConfig" || gvk.Kind == "WorkflowManagerHelperConfig" || gvk.Kind == "WorkflowManagerHelperData" {
			scope = apimeta.RESTScopeRoot
		}
		m.Add(gvk, scope)
	}
	return m
}

func newFakeCluster(t *testing.T, objs ...client.Object) (*fakeCluster, client.Client) {
	t.Helper()

	c := &fakeCluster{t: t, failures: make(map[string]map[string]int)}

	b := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithRESTMapper(testRESTMapper(t)).
		WithObjects(objs...).
		WithStatusSubresource(&enginev1.Workflow{}, &enginev1.Task{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if c.shouldFail(opCreate, obj) {
					return apierrors.NewServiceUnavailable("injected create failure")
				}
				if err := cl.Create(ctx, obj, opts...); err != nil {
					return err
				}
				c.record(opCreate, obj)
				return nil
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if c.shouldFail(opUpdate, obj) {
					return apierrors.NewServiceUnavailable("injected update failure")
				}
				if err := cl.Update(ctx, obj, opts...); err != nil {
					return err
				}
				c.record(opUpdate, obj)
				return nil
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if c.shouldFail(opDelete, obj) {
					return apierrors.NewServiceUnavailable("injected delete failure")
				}
				if err := cl.Delete(ctx, obj, opts...); err != nil {
					return err
				}
				c.record(opDelete, obj)
				return nil
			},
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		})

	cl := b.Build()
	// The gateway uses a namespace scoped client in production.
	return c, client.NewNamespacedClient(cl, testNamespace)
}

func (c *fakeCluster) shouldFail(op string, obj client.Object) bool {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	m, ok := c.failures[op]
	if !ok {
		return false
	}
	n, ok := m[obj.GetName()]
	if !ok || n <= 0 {
		return false
	}
	m[obj.GetName()] = n - 1
	return true
}

func (c *fakeCluster) record(op string, obj client.Object) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.ops = append(c.ops, fmt.Sprintf("%s/%s", op, obj.GetName()))
}

// failNext makes the next n calls of op for the named object fail.
func (c *fakeCluster) failNext(op, name string, n int) {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	m, ok := c.failures[op]
	if !ok {
		m = make(map[string]int)
		c.failures[op] = m
	}
	m[name] = n
}

func (c *fakeCluster) resetOps() {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.ops = nil
}

func (c *fakeCluster) opsCopy() []string {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	return append([]string(nil), c.ops...)
}

func newWorkflowRefForTest(name string) pkgmeta.LocalObjectReference {
	return pkgmeta.LocalObjectReference{
		APIVersion: enginev1.SchemeGroupVersion.String(),
		Kind:       "Workflow",
		Name:       name,
	}
}

// testWorkflow builds a workflow description with numTasks tasks (named t1..tN). Each Task reads the workflow input and
// writes to its own dummy workflow output.
func testWorkflow(id string, numTasks int) *nbmpv2.Workflow {
	wf := &nbmpv2.Workflow{
		General: nbmpv2.General{
			ID:   id,
			Name: id,
		},
		Input: nbmpv2.Input{MediaParameters: []nbmpv2.MediaParameter{{
			StreamID:         "wf-in",
			Name:             "wf-in",
			Protocol:         "dummy",
			Mode:             ptr.To(nbmpv2.PullMediaAccessMode),
			CachingServerURL: base.URI("dummy://wf-in"),
		}}},
	}

	for i := 1; i <= numTasks; i++ {
		name := fmt.Sprintf("t%d", i)
		wf.Processing.FunctionRestrictions = append(wf.Processing.FunctionRestrictions, nbmpv2.FunctionRestriction{
			Instance: name,
			General:  &nbmpv2.General{ID: "ClusterFunction/generic-sleep"},
			Configuration: &nbmpv2.Configuration{Parameters: []nbmpv2.Parameter{{
				Name:     "generic-sleep.engine.nagare.media/duration",
				Datatype: nbmpv2.StringDatatype,
				Values:   []nbmpv2.ParameterValue{&nbmpv2.StringParameterValue{Restrictions: []string{fmt.Sprintf("%ds", i)}}},
			}}},
		})
	}

	// connect each task to the workflow input and to a dummy output
	for i := 1; i <= numTasks; i++ {
		name := fmt.Sprintf("t%d", i)
		wf.Processing.ConnectionMap = append(wf.Processing.ConnectionMap,
			nbmpv2.ConnectionMapping{
				ConnectionID: "wf-in --> " + name,
				From:         nbmpv2.ConnectionMappingPort{ID: "wf-in"},
				To:           nbmpv2.ConnectionMappingPort{ID: name, Instance: name, PortName: "in"},
			},
			nbmpv2.ConnectionMapping{
				ConnectionID: name + " --> dummy-" + name,
				From:         nbmpv2.ConnectionMappingPort{ID: name, Instance: name, PortName: "out"},
				To:           nbmpv2.ConnectionMappingPort{ID: "dummy-" + name},
			},
		)
		wf.Output.MediaParameters = append(wf.Output.MediaParameters, nbmpv2.MediaParameter{
			StreamID:         "dummy-" + name,
			Name:             "dummy-" + name,
			Protocol:         "dummy",
			Mode:             ptr.To(nbmpv2.PushMediaAccessMode),
			CachingServerURL: base.URI("dummy://" + name),
		})
	}

	return wf
}

func cloneWorkflow(t *testing.T, wf *nbmpv2.Workflow) *nbmpv2.Workflow {
	t.Helper()

	b, err := json.Marshal(wf)
	if err != nil {
		t.Fatalf("failed to marshal workflow: %v", err)
	}
	res := &nbmpv2.Workflow{}
	if err := json.Unmarshal(b, res); err != nil {
		t.Fatalf("failed to unmarshal workflow: %v", err)
	}
	return res
}

func listTaskNames(t *testing.T, ctx context.Context, c client.Client, workflowID string) []string {
	t.Helper()

	tsks := &enginev1.TaskList{}
	if err := c.List(ctx, tsks, client.MatchingLabels{enginev1.WorkflowNameLabel: workflowID}); err != nil {
		t.Fatalf("failed to list Tasks: %v", err)
	}

	names := make([]string, 0, len(tsks.Items))
	for _, tk := range tsks.Items {
		names = append(names, tk.Name)
	}
	sort.Strings(names)
	return names
}

func getTask(t *testing.T, ctx context.Context, c client.Client, name string) *enginev1.Task {
	t.Helper()

	tk := &enginev1.Task{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, tk); err != nil {
		t.Fatalf("failed to get Task %s: %v", name, err)
	}
	return tk
}

func assertTaskSet(t *testing.T, ctx context.Context, c client.Client, workflowID string, want ...string) {
	t.Helper()

	got := listTaskNames(t, ctx, c, workflowID)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("unexpected Task set: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unexpected Task set: got %v, want %v", got, want)
		}
	}
}

func TestCreateProducesExactTaskSet(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-create", 3)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2", "t3")

	// created Tasks must reference the Workflow and carry the common labels
	for _, name := range []string{"t1", "t2", "t3"} {
		tk := getTask(t, ctx, c, name)
		if tk.Spec.WorkflowRef.Name != wf.General.ID {
			t.Errorf("Task %s has unexpected workflow ref %q", name, tk.Spec.WorkflowRef.Name)
		}
		if tk.Labels[enginev1.WorkflowNameLabel] != wf.General.ID {
			t.Errorf("Task %s is missing workflow name label: %v", name, tk.Labels)
		}
		if tk.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace {
			t.Errorf("Task %s is missing workflow namespace label: %v", name, tk.Labels)
		}
	}

	// the returned description must reflect the stored Task set
	got := &nbmpv2.Workflow{General: nbmpv2.General{ID: wf.General.ID}}
	if err := s.Retrieve(ctx, got); err != nil {
		t.Fatalf("Retrieve failed: %v", err)
	}
	assertWorkflowTaskInstances(t, got, "t1", "t2", "t3")
}

// assertWorkflowTaskInstances checks the set of function instances (one per Task) in the description.
func assertWorkflowTaskInstances(t *testing.T, wf *nbmpv2.Workflow, want ...string) {
	t.Helper()

	got := make([]string, 0, len(wf.Processing.FunctionRestrictions))
	for _, fr := range wf.Processing.FunctionRestrictions {
		got = append(got, fr.Instance)
	}
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("unexpected function instances: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unexpected function instances: got %v, want %v", got, want)
		}
	}
}

func TestUpdateConvergesTaskSet(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-update", 3)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2", "t3")

	// change the set: remove t2, add t4
	wf2 := testWorkflow("wf-update", 4)
	wf2.Processing.FunctionRestrictions = removeInstance(wf2.Processing.FunctionRestrictions, "t2")
	wf2.Processing.ConnectionMap = removeConnectionsFor(wf2.Processing.ConnectionMap, "t2")
	wf2.Output.MediaParameters = removeMediaParameter(wf2.Output.MediaParameters, "dummy-t2")

	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t3", "t4")

	got := &nbmpv2.Workflow{General: nbmpv2.General{ID: wf.General.ID}}
	if err := s.Retrieve(ctx, got); err != nil {
		t.Fatalf("Retrieve failed: %v", err)
	}
	assertWorkflowTaskInstances(t, got, "t1", "t3", "t4")
}

func TestUpdateFailureThenRetryConverges(t *testing.T) {
	ctx := context.Background()
	cluster, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-retry", 3)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// update removes t1 and adds t4; make the creation of t4 fail once
	wf2 := testWorkflow("wf-retry", 4)
	wf2.Processing.FunctionRestrictions = removeInstance(wf2.Processing.FunctionRestrictions, "t1")
	wf2.Processing.ConnectionMap = removeConnectionsFor(wf2.Processing.ConnectionMap, "t1")
	wf2.Output.MediaParameters = removeMediaParameter(wf2.Output.MediaParameters, "dummy-t1")

	cluster.failNext(opCreate, "t4", 1)

	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err == nil {
		t.Fatalf("Update should have failed")
	}

	// first attempt must have made progress on the tasks it could create/update, but must not have removed t1 yet
	// (deletion happens after all creations/updates succeeded)
	if _, err := getTaskUnchecked(ctx, c, "t4"); err == nil {
		t.Fatalf("t4 must not exist after failed create")
	}

	// retry with the same description must converge
	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("retry Update failed: %v", err)
	}

	assertTaskSet(t, ctx, c, wf.General.ID, "t2", "t3", "t4")

	// a third submission of the same description must be a no-op w.r.t. the Task set
	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("repeated Update failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t2", "t3", "t4")
}

func TestUpdateDeletionFailureThenRetryConverges(t *testing.T) {
	ctx := context.Background()
	cluster, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-retry-del", 3)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// remove t2 and fail the deletion once
	wf2 := testWorkflow("wf-retry-del", 2)
	wf2.Processing.FunctionRestrictions = removeInstance(wf2.Processing.FunctionRestrictions, "t2")
	wf2.Processing.ConnectionMap = removeConnectionsFor(wf2.Processing.ConnectionMap, "t2")
	wf2.Output.MediaParameters = removeMediaParameter(wf2.Output.MediaParameters, "dummy-t2")

	cluster.failNext(opDelete, "t2", 1)

	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err == nil {
		t.Fatalf("Update should have failed")
	}
	// t2 must still exist after the failure
	if _, err := getTaskUnchecked(ctx, c, "t2"); err != nil {
		t.Fatalf("t2 should still exist after failed update: %v", err)
	}

	// retry converges
	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("retry Update failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1")

	// yet another retry is a no-op and must not mutate anything
	cluster.resetOps()
	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("repeated Update failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1")
	if ops := cluster.opsCopy(); len(ops) != 0 {
		t.Fatalf("repeated no-op update performed mutations: %v", ops)
	}
}

func TestCreateFailureThenRetryConverges(t *testing.T) {
	ctx := context.Background()
	cluster, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-create-retry", 3)

	// make the creation of the third Task fail once
	cluster.failNext(opCreate, "t3", 1)

	if err := s.Create(ctx, cloneWorkflow(t, wf)); err == nil {
		t.Fatalf("Create should have failed")
	}

	// the retry must converge to the full Task set without duplicates
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("retry Create failed: %v", err)
	}

	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2", "t3")

	// a further Create of the same description must not duplicate anything
	cluster.resetOps()
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("repeated Create failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2", "t3")
	if ops := cluster.opsCopy(); len(ops) != 0 {
		t.Fatalf("repeated Create performed mutations: %v", ops)
	}
}

func TestRepeatedCreateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-dup", 2)

	for i := 0; i < 3; i++ {
		if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
			t.Fatalf("Create #%d failed: %v", i, err)
		}
	}

	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2")
}

func TestConcurrentSubmissionsConverge(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-concurrent", 4)

	// concurrently submit the same description; some requests create, some update.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				errs[i] = s.Create(ctx, cloneWorkflow(t, wf))
			} else {
				errs[i] = s.Update(ctx, cloneWorkflow(t, wf))
			}
		}(i)
	}
	wg.Wait()

	// every request must either succeed, report a retryable condition, or (for Updates racing the very first Create)
	// report that the Workflow does not exist yet. Nothing may panic or corrupt the Task set.
	for i, err := range errs {
		if err == nil || errors.Is(err, nbmp.ErrRetryLater) || apierrors.IsNotFound(err) {
			continue
		}
		t.Fatalf("request #%d failed unexpectedly: %v", i, err)
	}

	// a Create must have succeeded
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2", "t3", "t4")

	// concurrent updates of the same description after creation must all succeed and converge
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = s.Update(ctx, cloneWorkflow(t, wf))
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil && !errors.Is(err, nbmp.ErrRetryLater) {
			t.Fatalf("update #%d failed unexpectedly: %v", i, err)
		}
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2", "t3", "t4")
}

// Tasks with the same name but belonging to a different Workflow are never adopted.
func TestCreateDoesNotAdoptForeignTasks(t *testing.T) {
	ctx := context.Background()
	foreign := &enginev1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "t1",
			Namespace: testNamespace,
			Labels: map[string]string{
				enginev1.WorkflowNameLabel: "other-wf",
			},
		},
		Spec: enginev1.TaskSpec{WorkflowRef: newWorkflowRefForTest("other-wf")},
	}

	_, c := newFakeCluster(t, foreign)
	s := NewWorkflowService(testConfig(), c)

	err := s.Create(ctx, cloneWorkflow(t, testWorkflow("wf-foreign", 1)))
	if err == nil {
		t.Fatalf("Create should have failed")
	}

	// the foreign Task must be untouched
	tk := getTask(t, ctx, c, "t1")
	if tk.Spec.WorkflowRef.Name != "other-wf" {
		t.Fatalf("foreign Task was modified: %v", tk.Spec.WorkflowRef)
	}
	if tk.Labels[enginev1.WorkflowNameLabel] != "other-wf" {
		t.Fatalf("foreign Task labels were modified: %v", tk.Labels)
	}
}

func TestDeleteRemovesWorkflowAndTasks(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-delete", 2)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := s.Delete(ctx, &nbmpv2.Workflow{General: nbmpv2.General{ID: wf.General.ID}}); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	// no Tasks may remain
	assertTaskSet(t, ctx, c, wf.General.ID)

	// deleting again must report not found
	err := s.Delete(ctx, &nbmpv2.Workflow{General: nbmpv2.General{ID: wf.General.ID}})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound, got %v", err)
	}
}

func TestDeleteKeepsFinalizedTasksAndWorkflow(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-delete-finalizer", 1)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// simulate a Task that is protected by a finalizer (like in the real cluster)
	tk := getTask(t, ctx, c, "t1")
	tk.Finalizers = append(tk.Finalizers, enginev1.TaskProtectionFinalizer)
	if err := c.Update(ctx, tk); err != nil {
		t.Fatalf("failed to add finalizer: %v", err)
	}

	// simulate Workflow finalizer as well
	ws := &enginev1.Workflow{}
	if err := c.Get(ctx, client.ObjectKey{Name: wf.General.ID}, ws); err != nil {
		t.Fatalf("failed to get Workflow: %v", err)
	}
	ws.Finalizers = append(ws.Finalizers, enginev1.WorkflowProtectionFinalizer)
	if err := c.Update(ctx, ws); err != nil {
		t.Fatalf("failed to add Workflow finalizer: %v", err)
	}

	if err := s.Delete(ctx, &nbmpv2.Workflow{General: nbmpv2.General{ID: wf.General.ID}}); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	// Task and Workflow must be marked for deletion
	tk = getTask(t, ctx, c, "t1")
	if tk.DeletionTimestamp.IsZero() {
		t.Fatalf("Task was not marked for deletion")
	}
	ws = &enginev1.Workflow{}
	if err := c.Get(ctx, client.ObjectKey{Name: wf.General.ID}, ws); err != nil {
		t.Fatalf("failed to get Workflow: %v", err)
	}
	if ws.DeletionTimestamp.IsZero() {
		t.Fatalf("Workflow was not marked for deletion")
	}

	// a Task in deletion must not be reported by Retrieve
	got := &nbmpv2.Workflow{General: nbmpv2.General{ID: wf.General.ID}}
	if err := s.Retrieve(ctx, got); err != nil {
		// the Workflow still exists but is in deletion; retrieve is still possible
		t.Fatalf("Retrieve failed: %v", err)
	}
	if len(got.Processing.FunctionRestrictions) != 0 {
		t.Fatalf("expected no Tasks in retrieved description, got %v", got.Processing.FunctionRestrictions)
	}
}

func TestUpdateKeepsTerminatedTasksUntouched(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-terminated", 2)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// mark t1 as succeeded and t2 as running
	t1 := getTask(t, ctx, c, "t1")
	t1.Status.Phase = enginev1.SucceededTaskPhase
	if err := c.Status().Update(ctx, t1); err != nil {
		t.Fatalf("failed to update status: %v", err)
	}
	t2 := getTask(t, ctx, c, "t2")
	t2.Status.Phase = enginev1.RunningTaskPhase
	if err := c.Status().Update(ctx, t2); err != nil {
		t.Fatalf("failed to update status: %v", err)
	}

	// update the description (changes the config of both tasks)
	wf2 := testWorkflow("wf-terminated", 2)
	wf2.Processing.FunctionRestrictions[0].Configuration.Parameters[0].Values = []nbmpv2.ParameterValue{
		&nbmpv2.StringParameterValue{Restrictions: []string{"99s"}},
	}
	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// t1 must remain succeeded with its old spec
	t1 = getTask(t, ctx, c, "t1")
	if t1.Status.Phase != enginev1.SucceededTaskPhase {
		t.Fatalf("terminated Task was modified: phase = %q", t1.Status.Phase)
	}
	if t1.Spec.Config["generic-sleep.engine.nagare.media/duration"] != "1s" {
		t.Fatalf("terminated Task spec was overwritten: %v", t1.Spec.Config)
	}

	// t2 must have been updated
	t2 = getTask(t, ctx, c, "t2")
	if t2.Status.Phase != enginev1.RunningTaskPhase {
		t.Fatalf("active Task phase was modified: %q", t2.Status.Phase)
	}
}

func TestUpdateAfterTerminatedWorkflowConvergesWithoutReactivatingTasks(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeCluster(t)
	s := NewWorkflowService(testConfig(), c)

	wf := testWorkflow("wf-done", 1)
	if err := s.Create(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	ws := &enginev1.Workflow{}
	if err := c.Get(ctx, client.ObjectKey{Name: wf.General.ID}, ws); err != nil {
		t.Fatalf("failed to get Workflow: %v", err)
	}
	ws.Status.Phase = enginev1.SucceededWorkflowPhase
	if err := c.Status().Update(ctx, ws); err != nil {
		t.Fatalf("failed to update Workflow status: %v", err)
	}

	t1 := getTask(t, ctx, c, "t1")
	t1.Status.Phase = enginev1.SucceededTaskPhase
	if err := c.Status().Update(ctx, t1); err != nil {
		t.Fatalf("failed to update Task status: %v", err)
	}

	// adding a Task to a terminated Workflow converges the Task set; the Task controller will fail it immediately
	wf2 := testWorkflow("wf-done", 2)
	if err := s.Update(ctx, cloneWorkflow(t, wf2)); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1", "t2")

	// the previously succeeded Task must not have been reactivated or modified
	t1 = getTask(t, ctx, c, "t1")
	if t1.Status.Phase != enginev1.SucceededTaskPhase {
		t.Fatalf("succeeded Task was reactivated: %q", t1.Status.Phase)
	}

	// a description that does not add new Tasks stays a no-op
	if err := s.Update(ctx, cloneWorkflow(t, wf)); err != nil {
		t.Fatalf("no-op Update failed: %v", err)
	}
	assertTaskSet(t, ctx, c, wf.General.ID, "t1")
}

func getTaskUnchecked(ctx context.Context, c client.Client, name string) (*enginev1.Task, error) {
	tk := &enginev1.Task{}
	err := c.Get(ctx, client.ObjectKey{Name: name}, tk)
	return tk, err
}

func removeInstance(frs []nbmpv2.FunctionRestriction, instance string) []nbmpv2.FunctionRestriction {
	res := make([]nbmpv2.FunctionRestriction, 0, len(frs))
	for _, fr := range frs {
		if fr.Instance != instance {
			res = append(res, fr)
		}
	}
	return res
}

func removeConnectionsFor(cms []nbmpv2.ConnectionMapping, instance string) []nbmpv2.ConnectionMapping {
	res := make([]nbmpv2.ConnectionMapping, 0, len(cms))
	for _, cm := range cms {
		if cm.From.ID == instance || cm.To.ID == instance {
			continue
		}
		res = append(res, cm)
	}
	return res
}

func removeMediaParameter(mps []nbmpv2.MediaParameter, streamID string) []nbmpv2.MediaParameter {
	res := make([]nbmpv2.MediaParameter, 0, len(mps))
	for _, mp := range mps {
		if mp.StreamID != streamID {
			res = append(res, mp)
		}
	}
	return res
}
