package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
)

type jcFixture struct {
	t       *testing.T
	c       client.Client
	r       *JobClusterReconciler
	runner  *fakeRunner
	jc      *v1alpha1.JobCluster
	cluster *clusterv1.Cluster
}

func newJCFixture(t *testing.T, mutate func(f *jcFixture)) *jcFixture {
	t.Helper()
	f := &jcFixture{t: t, runner: &fakeRunner{}}
	f.cluster = ctCluster("c1", false)
	f.jc = &v1alpha1.JobCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "c1", Namespace: ctNS,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: "c1", UID: f.cluster.UID}},
		},
	}
	if mutate != nil {
		mutate(f)
	}
	ctSetNotPaused(f.jc)
	f.c = ctClient(t, f.cluster, f.jc)
	f.r = &JobClusterReconciler{Client: f.c, Scheme: f.c.Scheme(), Steps: f.runner}
	return f
}

func (f *jcFixture) reconcile() ctrl.Result {
	f.t.Helper()
	res, err := f.r.Reconcile(context.Background(), ctRequest(f.jc.Name))
	if err != nil {
		f.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (f *jcFixture) get() *v1alpha1.JobCluster {
	f.t.Helper()
	jc := &v1alpha1.JobCluster{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.jc), jc); err != nil {
		f.t.Fatalf("Get: %v", err)
	}
	return jc
}

func (f *jcFixture) gone() bool {
	f.t.Helper()
	err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.jc), &v1alpha1.JobCluster{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatal(err)
	}
	return apierrors.IsNotFound(err)
}

func ctStep(name string) v1alpha1.Step {
	return v1alpha1.Step{Name: name, TemplateRef: &corev1.LocalObjectReference{Name: "t"}}
}

func TestJobClusterWaitingForOwner(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.jc.OwnerReferences = nil })
	f.reconcile()
	jc := f.get()
	ctExpectCondition(t, jc.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.WaitingForOwnerReason)
	if len(jc.Finalizers) != 0 {
		t.Fatalf("finalizers = %v", jc.Finalizers)
	}
}

func TestJobClusterExternallyManagedIsSkipped(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.jc.Annotations = map[string]string{clusterv1.ManagedByAnnotation: ""} })
	f.reconcile()
	jc := f.get()
	if len(jc.Finalizers) != 0 || ctCondition(jc.Status.Conditions, v1alpha1.ReadyCondition) != nil || len(f.runner.calls) != 0 {
		t.Fatalf("externally managed object touched: %+v %v", jc, f.runner.calls)
	}
}

func TestJobClusterNoStepsProvisionsImmediately(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) {
		f.jc.Spec.FailureDomains = []clusterv1.FailureDomain{{Name: "dc-a", ControlPlane: ptr.To(true)}, {Name: "dc-b"}}
	})
	f.reconcile()
	jc := f.get()
	if !ptr.Deref(jc.Status.Initialization.Provisioned, false) {
		t.Fatal("not provisioned")
	}
	ctExpectCondition(t, jc.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)
	if !slices.Contains(jc.Finalizers, v1alpha1.JobClusterFinalizer) {
		t.Fatalf("finalizers = %v", jc.Finalizers)
	}
	if len(jc.Status.FailureDomains) != 2 || jc.Status.FailureDomains[0].Name != "dc-a" {
		t.Fatalf("failure domains not copied: %+v", jc.Status.FailureDomains)
	}
	// provisioned must not wait for the endpoint.
	if !jc.Spec.ControlPlaneEndpoint.IsZero() {
		t.Fatalf("endpoint = %+v", jc.Spec.ControlPlaneEndpoint)
	}
}

func TestJobClusterStepsAndReservedOutputs(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) {
		f.jc.Spec.Create = []v1alpha1.Step{ctStep("reserve-vip")}
		f.jc.Spec.FailureDomains = []clusterv1.FailureDomain{{Name: "from-spec"}}
		f.jc.Spec.Params = map[string]string{"a": "b"}
	})
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Running: true, RunningStep: "reserve-vip", Statuses: []v1alpha1.StepStatus{{Name: "reserve-vip", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepRunning}}}, nil
	}
	res := f.reconcile()
	if res.RequeueAfter != stepRequeueInterval {
		t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
	jc := f.get()
	ctExpectCondition(t, jc.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason)
	if ptr.Deref(jc.Status.Initialization.Provisioned, false) {
		t.Fatal("provisioned too early")
	}
	req := f.runner.requests[0]
	if req.Identity != (engine.Identity{ClusterName: "c1", Namespace: ctNS}) {
		t.Fatalf("identity = %+v", req.Identity)
	}
	if req.Host != nil || req.BootstrapSecretName != "" || req.Sizing.Flavor != "" || req.Sizing.Resources != nil || req.OwnerParams["a"] != "b" {
		t.Fatalf("a JobCluster request must only carry cluster identity and params: %+v", req)
	}

	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Done: true, Statuses: []v1alpha1.StepStatus{{Name: "reserve-vip", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepSucceeded}},
			Completed: []engine.CompletedStep{{Name: "reserve-vip", Output: engine.StepOutput{
				Outputs:              map[string]string{"ip": "10.0.0.5"},
				ControlPlaneEndpoint: &clusterv1.APIEndpoint{Host: "10.0.0.5", Port: 6443},
				FailureDomains:       []clusterv1.FailureDomain{{Name: "from-step", ControlPlane: ptr.To(true)}},
			}}}}, nil
	}
	f.reconcile()
	jc = f.get()
	if jc.Spec.ControlPlaneEndpoint.Host != "10.0.0.5" || jc.Spec.ControlPlaneEndpoint.Port != 6443 {
		t.Fatalf("endpoint = %+v", jc.Spec.ControlPlaneEndpoint)
	}
	if len(jc.Status.FailureDomains) != 1 || jc.Status.FailureDomains[0].Name != "from-step" {
		t.Fatalf("failure domains = %+v", jc.Status.FailureDomains)
	}
	if jc.Status.Outputs["reserve-vip"]["ip"] != "10.0.0.5" {
		t.Fatalf("outputs = %v", jc.Status.Outputs)
	}
	if !ptr.Deref(jc.Status.Initialization.Provisioned, false) {
		t.Fatal("not provisioned")
	}
	ctExpectCondition(t, jc.Status.Conditions, v1alpha1.StepsCompletedCondition, metav1.ConditionTrue, v1alpha1.StepsSucceededReason)

	// The step failure domains survive later reconciles.
	f.reconcile()
	if got := f.get().Status.FailureDomains; len(got) != 1 || got[0].Name != "from-step" {
		t.Fatalf("failure domains reset: %+v", got)
	}
}

func TestJobClusterUserEndpointWins(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) {
		f.jc.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: "vip.example.com", Port: 6443}
		f.jc.Spec.Create = []v1alpha1.Step{ctStep("s")}
	})
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Done: true, Statuses: req.Statuses, Completed: []engine.CompletedStep{{Name: "s", Output: engine.StepOutput{
			ControlPlaneEndpoint: &clusterv1.APIEndpoint{Host: "other", Port: 1},
		}}}}, nil
	}
	f.reconcile()
	if got := f.get().Spec.ControlPlaneEndpoint; got.Host != "vip.example.com" {
		t.Fatalf("endpoint overwritten: %+v", got)
	}
}

func TestJobClusterStepFailed(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.jc.Spec.Create = []v1alpha1.Step{ctStep("s")} })
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Failed: true, FailedStep: "s", FailedJob: "c1-create-s", FailedPod: "pod-1", Statuses: req.Statuses}, nil
	}
	f.reconcile()
	jc := f.get()
	c := ctExpectCondition(t, jc.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	if !strings.Contains(c.Message, "c1-create-s") || !strings.Contains(c.Message, "pod-1") {
		t.Fatalf("message = %q", c.Message)
	}
	if ptr.Deref(jc.Status.Initialization.Provisioned, false) {
		t.Fatal("provisioned despite failure")
	}
}

func TestJobClusterRetryAnnotation(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) {
		f.jc.Spec.Create = []v1alpha1.Step{ctStep("s")}
		f.jc.Annotations = map[string]string{v1alpha1.RetryAnnotation: "a"}
	})
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Running: true, RunningStep: "s", Statuses: req.Statuses}, nil
	}
	f.reconcile()
	f.reconcile()
	if !f.runner.requests[0].RetryFailed || f.runner.requests[1].RetryFailed {
		t.Fatalf("retry flags = %v %v", f.runner.requests[0].RetryFailed, f.runner.requests[1].RetryFailed)
	}
	if f.get().Status.LastRetry != "a" {
		t.Fatal("lastRetry not recorded")
	}
}

func TestJobClusterStatePVC(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.jc.Spec.State = &v1alpha1.StateSpec{Size: *ctQuantity("10Mi")} })
	f.reconcile()
	jc := f.get()
	if jc.Status.StatePVC != "c1-state" {
		t.Fatalf("statePVC = %q", jc.Status.StatePVC)
	}
	ctExpectCondition(t, jc.Status.Conditions, v1alpha1.StateReadyCondition, metav1.ConditionTrue, v1alpha1.StateReadyReason)
}

func TestJobClusterInvalidSpec(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.jc.Spec.Create = []v1alpha1.Step{{Name: "bad"}} })
	f.reconcile()
	ctExpectCondition(t, f.get().Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.InvalidSpecReason)
}

func TestJobClusterPause(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.cluster.Spec.Paused = ptr.To(true) })
	f.reconcile()
	jc := f.get()
	ctExpectCondition(t, jc.Status.Conditions, clusterv1.PausedCondition, metav1.ConditionTrue, clusterv1.PausedReason)
	if ptr.Deref(jc.Status.Initialization.Provisioned, false) || len(f.runner.calls) != 0 {
		t.Fatal("paused object reconciled")
	}
}

func TestJobClusterDelete(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) {
		f.jc.Finalizers = []string{v1alpha1.JobClusterFinalizer}
		f.jc.Spec.Create = []v1alpha1.Step{ctStep("reserve")}
		f.jc.Spec.Delete = []v1alpha1.Step{ctStep("release")}
		f.jc.Status.Steps = []v1alpha1.StepStatus{{Name: "reserve", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepRunning}}
	})
	if err := f.c.Delete(context.Background(), f.jc); err != nil {
		t.Fatal(err)
	}

	// Running delete step: stays in Deleting.
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Running: true, RunningStep: "release", Statuses: req.Statuses}, nil
	}
	res := f.reconcile()
	if res.RequeueAfter != stepRequeueInterval {
		t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
	ctExpectCondition(t, f.get().Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.DeletingReason)

	// Failed delete step: stuck with StepFailed.
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Failed: true, FailedStep: "release", Statuses: req.Statuses}, nil
	}
	f.reconcile()
	ctExpectCondition(t, f.get().Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	if f.gone() {
		t.Fatal("finalizer removed after failure")
	}

	// Success: PVC deleted, finalizer removed.
	f.runner.calls = nil
	f.runner.reconcile = nil
	f.reconcile()
	want := []string{"cancel:create", "reconcile:delete", "deletePVC"}
	if !slices.Equal(f.runner.calls, want) {
		t.Fatalf("calls = %v, want %v", f.runner.calls, want)
	}
	if !f.gone() {
		t.Fatal("finalizer not removed")
	}
}

func TestJobClusterDeleteWithoutClusterDoesNotBlock(t *testing.T) {
	f := newJCFixture(t, func(f *jcFixture) { f.jc.Finalizers = []string{v1alpha1.JobClusterFinalizer} })
	if err := f.c.Delete(context.Background(), f.jc); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(context.Background(), f.cluster); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if !f.gone() {
		t.Fatal("deletion blocked by the missing Cluster")
	}
}
