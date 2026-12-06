package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
	"github.com/willena/clusterapi-job-provider/internal/pool"
)

type jmFixture struct {
	t       *testing.T
	c       client.Client
	r       *JobMachineReconciler
	runner  *fakeRunner
	pool    *fakePool
	jm      *v1alpha1.JobMachine
	machine *clusterv1.Machine
	cluster *clusterv1.Cluster
}

// newJMFixture builds a ready-to-reconcile fixture: a provisioned Cluster, a Machine with bootstrap data and a JobMachine.
func newJMFixture(t *testing.T, mutate func(f *jmFixture)) *jmFixture {
	t.Helper()
	f := &jmFixture{t: t, runner: &fakeRunner{}, pool: &fakePool{}}
	f.cluster = ctCluster("c1", true)
	f.machine = ctMachine("m1", "c1", ptr.To("m1-bootstrap"), false)
	f.jm = ctJobMachine("m1", f.machine)
	if mutate != nil {
		mutate(f)
	}
	// The first pass of a fresh object only writes the Paused condition and ends (the patch triggers the next
	// reconcile in a real cluster): start with that condition in place.
	ctSetNotPaused(f.jm)
	f.c = ctClient(t, f.cluster, f.machine, f.jm)
	f.r = &JobMachineReconciler{Client: f.c, Scheme: f.c.Scheme(), Steps: f.runner, Pool: f.pool}
	return f
}

func (f *jmFixture) reconcile() ctrl.Result {
	f.t.Helper()
	res, err := f.r.Reconcile(context.Background(), ctRequest(f.jm.Name))
	if err != nil {
		f.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (f *jmFixture) get() *v1alpha1.JobMachine {
	f.t.Helper()
	jm := &v1alpha1.JobMachine{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.jm), jm); err != nil {
		f.t.Fatalf("Get: %v", err)
	}
	return jm
}

func (f *jmFixture) gone() bool {
	f.t.Helper()
	err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.jm), &v1alpha1.JobMachine{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatal(err)
	}
	return apierrors.IsNotFound(err)
}

func (f *jmFixture) markDeleting() {
	f.t.Helper()
	if err := f.c.Delete(context.Background(), f.jm); err != nil {
		f.t.Fatal(err)
	}
}

func TestJobMachineWaitingForOwner(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) { f.jm = ctJobMachine("m1", nil) })
	f.reconcile()
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.WaitingForOwnerReason)
	if len(jm.Finalizers) != 0 {
		t.Fatalf("finalizer added without owner: %v", jm.Finalizers)
	}
	if len(f.runner.calls) != 0 {
		t.Fatalf("unexpected engine calls %v", f.runner.calls)
	}
}

func TestJobMachineWaitingForClusterInfrastructure(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) { f.cluster = ctCluster("c1", false) })
	f.reconcile()
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.WaitingForClusterInfrastructureReason)
	ctExpectCondition(t, jm.Status.Conditions, clusterv1.PausedCondition, metav1.ConditionFalse, clusterv1.NotPausedReason)
	if !slices.Contains(jm.Finalizers, v1alpha1.JobMachineFinalizer) {
		t.Fatalf("finalizer missing: %v", jm.Finalizers)
	}
	if len(f.runner.calls) != 0 {
		t.Fatalf("unexpected engine calls %v", f.runner.calls)
	}
}

func TestJobMachineWaitingForBootstrapData(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) { f.machine = ctMachine("m1", "c1", nil, false) })
	f.reconcile()
	ctExpectCondition(t, f.get().Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.WaitingForBootstrapDataReason)
	if len(f.runner.calls) != 0 {
		t.Fatalf("unexpected engine calls %v", f.runner.calls)
	}
}

func TestJobMachineInvalidSpec(t *testing.T) {
	for name, mutate := range map[string]func(*v1alpha1.JobMachineSpec){
		"no sizing":      func(s *v1alpha1.JobMachineSpec) { s.Flavor = "" },
		"fractional cpu": func(s *v1alpha1.JobMachineSpec) { s.Resources = &v1alpha1.MachineSizing{CPU: ctQuantity("1500m")} },
		"negative mem":   func(s *v1alpha1.JobMachineSpec) { s.Resources = &v1alpha1.MachineSizing{Memory: ctQuantity("-1Gi")} },
		"step without job": func(s *v1alpha1.JobMachineSpec) {
			s.Create = []v1alpha1.Step{{Name: "x"}}
		},
		"duplicate step": func(s *v1alpha1.JobMachineSpec) {
			s.Create = append(s.Create, s.Create[0])
		},
		"bad selector": func(s *v1alpha1.JobMachineSpec) {
			s.HostSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Bogus"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newJMFixture(t, func(f *jmFixture) { mutate(&f.jm.Spec) })
			f.reconcile()
			ctExpectCondition(t, f.get().Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.InvalidSpecReason)
			if len(f.runner.calls) != 0 {
				t.Fatalf("unexpected engine calls %v", f.runner.calls)
			}
		})
	}
}

func TestJobMachineRunningThenDone(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) {
		f.machine = ctMachine("m1", "c1", ptr.To("m1-bootstrap"), true)
		f.jm = ctJobMachine("m1", f.machine)
	})
	running := engine.Result{
		Running: true, RunningStep: "order",
		Statuses: []v1alpha1.StepStatus{{Name: "order", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepRunning, JobName: "m1-create-order"}},
	}
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) { return running, nil }

	res := f.reconcile()
	if res.RequeueAfter != stepRequeueInterval {
		t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason)
	c := ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason)
	if !strings.Contains(c.Message, "order") {
		t.Fatalf("message %q does not name the step", c.Message)
	}
	if len(jm.Status.Steps) != 1 || jm.Status.Steps[0].Phase != v1alpha1.StepRunning {
		t.Fatalf("steps not stored: %+v", jm.Status.Steps)
	}
	if ptr.Deref(jm.Status.Initialization.Provisioned, false) {
		t.Fatal("provisioned too early")
	}
	// The default providerID is stored right away so every step sees the same value.
	if jm.Spec.ProviderID != "job://default/m1" {
		t.Fatalf("providerID = %q", jm.Spec.ProviderID)
	}

	// Request contract.
	req := f.runner.requests[0]
	if req.Stage != v1alpha1.CreateStage || len(req.Steps) != 1 {
		t.Fatalf("bad stage/steps: %+v", req)
	}
	want := engine.Identity{
		ClusterName: "c1", MachineName: "m1", Namespace: ctNS, MachineUID: "m1-uid",
		Role: "control-plane", ProviderID: "job://default/m1", FailureDomain: "dc-a",
	}
	if req.Identity != want {
		t.Fatalf("identity = %+v, want %+v", req.Identity, want)
	}
	if req.BootstrapSecretName != "m1-bootstrap" || req.Sizing.Flavor != "medium" || req.Host != nil || req.RetryFailed {
		t.Fatalf("bad request: %+v", req)
	}

	// The Job succeeds.
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{
			Done:     true,
			Statuses: []v1alpha1.StepStatus{{Name: "order", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepSucceeded}},
			Completed: []engine.CompletedStep{{Name: "order", Output: engine.StepOutput{
				Outputs: map[string]string{"vmId": "1234"},
			}}},
		}, nil
	}
	f.reconcile()
	jm = f.get()
	if !ptr.Deref(jm.Status.Initialization.Provisioned, false) {
		t.Fatal("not provisioned")
	}
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.StepsCompletedCondition, metav1.ConditionTrue, v1alpha1.StepsSucceededReason)
	if jm.Spec.ProviderID != "job://default/m1" {
		t.Fatalf("providerID = %q", jm.Spec.ProviderID)
	}
	if jm.Status.Outputs["order"]["vmId"] != "1234" {
		t.Fatalf("outputs = %v", jm.Status.Outputs)
	}
	if jm.Status.FailureDomain != "dc-a" {
		t.Fatalf("failureDomain = %q", jm.Status.FailureDomain)
	}
	if len(jm.Status.Addresses) != 0 {
		t.Fatalf("addresses should stay empty: %v", jm.Status.Addresses)
	}

	// Once provisioned the engine is not called again.
	n := len(f.runner.calls)
	f.reconcile()
	if len(f.runner.calls) != n {
		t.Fatalf("engine called after provisioning: %v", f.runner.calls[n:])
	}
	ctExpectCondition(t, f.get().Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)
}

func TestJobMachineAppliesStepOutputs(t *testing.T) {
	f := newJMFixture(t, nil)
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{
			Done:     true,
			Statuses: []v1alpha1.StepStatus{{Name: "order", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepSucceeded}},
			Completed: []engine.CompletedStep{{Name: "order", Output: engine.StepOutput{
				ProviderID:    "vsphere://vm-42",
				Addresses:     []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP, Address: "10.1.2.3"}},
				FailureDomain: "dc-b",
				Resources:     &engine.ReportedResources{CPU: ctQuantity("4"), Memory: ctQuantity("16Gi")},
				Outputs:       map[string]string{"orderId": "99"},
			}}},
		}, nil
	}
	f.reconcile()
	jm := f.get()
	if jm.Spec.ProviderID != "vsphere://vm-42" {
		t.Fatalf("providerID = %q", jm.Spec.ProviderID)
	}
	if len(jm.Status.Addresses) != 1 || jm.Status.Addresses[0].Address != "10.1.2.3" {
		t.Fatalf("addresses = %v", jm.Status.Addresses)
	}
	if jm.Status.FailureDomain != "dc-b" {
		t.Fatalf("failureDomain = %q", jm.Status.FailureDomain)
	}
	if r := jm.Status.Resources; r == nil || r.CPU.Cmp(*ctQuantity("4")) != 0 || r.Memory.Cmp(*ctQuantity("16Gi")) != 0 || r.Disk != nil {
		t.Fatalf("resources = %+v", r)
	}
	if jm.Status.Outputs["order"]["orderId"] != "99" {
		t.Fatalf("outputs = %v", jm.Status.Outputs)
	}
	if !ptr.Deref(jm.Status.Initialization.Provisioned, false) {
		t.Fatal("not provisioned")
	}
}

func TestJobMachineStartsNextStepAfterCompletion(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.Create = append(f.jm.Spec.Create, v1alpha1.Step{Name: "configure", TemplateRef: &corev1.LocalObjectReference{Name: "t"}})
	})
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		switch call {
		case 0:
			return engine.Result{
				Statuses:  []v1alpha1.StepStatus{{Name: "order", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepSucceeded}},
				Completed: []engine.CompletedStep{{Name: "order", Output: engine.StepOutput{Outputs: map[string]string{"vmId": "1"}}}},
			}, nil
		default:
			if req.Outputs["order"]["vmId"] != "1" || len(req.Statuses) != 1 {
				t.Errorf("second call did not see the first result: %+v", req)
			}
			return engine.Result{Running: true, RunningStep: "configure", Statuses: append(req.Statuses, v1alpha1.StepStatus{Name: "configure", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepRunning})}, nil
		}
	}
	f.reconcile()
	if len(f.runner.requests) != 2 {
		t.Fatalf("expected 2 engine calls, got %d", len(f.runner.requests))
	}
	jm := f.get()
	if jm.Status.Outputs["order"]["vmId"] != "1" || len(jm.Status.Steps) != 2 {
		t.Fatalf("progress not persisted: %+v", jm.Status)
	}
}

func TestJobMachineStepFailed(t *testing.T) {
	f := newJMFixture(t, nil)
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{
			Failed: true, FailedStep: "order", FailedJob: "m1-create-order", FailedPod: "m1-create-order-abcde", Message: "BackoffLimitExceeded",
			Statuses: []v1alpha1.StepStatus{{Name: "order", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepFailed}},
		}, nil
	}
	res := f.reconcile()
	if res.RequeueAfter != 0 {
		t.Fatalf("failed steps must not requeue: %v", res)
	}
	jm := f.get()
	c := ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	for _, want := range []string{"order", "m1-create-order", "m1-create-order-abcde"} {
		if !strings.Contains(c.Message, want) {
			t.Fatalf("message %q lacks %q", c.Message, want)
		}
	}
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	if ptr.Deref(jm.Status.Initialization.Provisioned, false) {
		t.Fatal("provisioned despite failure")
	}
}

func TestJobMachineRetryAnnotation(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) { f.jm.Annotations = map[string]string{v1alpha1.RetryAnnotation: "1"} })
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Running: true, RunningStep: "order", Statuses: req.Statuses}, nil
	}
	f.reconcile()
	if !f.runner.requests[0].RetryFailed {
		t.Fatal("retry not requested")
	}
	if got := f.get().Status.LastRetry; got != "1" {
		t.Fatalf("lastRetry = %q", got)
	}
	f.reconcile()
	if f.runner.requests[1].RetryFailed {
		t.Fatal("retry requested twice for the same value")
	}

	jm := f.get()
	jm.Annotations[v1alpha1.RetryAnnotation] = "2"
	if err := f.c.Update(context.Background(), jm); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if !f.runner.requests[2].RetryFailed {
		t.Fatal("retry not requested for a new value")
	}
	if got := f.get().Status.LastRetry; got != "2" {
		t.Fatalf("lastRetry = %q", got)
	}
}

func TestJobMachineStatePVC(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.State = &v1alpha1.StateSpec{Size: *ctQuantity("100Mi")}
	})
	f.reconcile()
	jm := f.get()
	if jm.Status.StatePVC != "m1-state" {
		t.Fatalf("statePVC = %q", jm.Status.StatePVC)
	}
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.StateReadyCondition, metav1.ConditionTrue, v1alpha1.StateReadyReason)
	if f.runner.calls[0] != "ensurePVC" || f.runner.requests[0].StatePVCName != "m1-state" {
		t.Fatalf("PVC must be ensured before the steps and passed to them: %v %+v", f.runner.calls, f.runner.requests[0])
	}
}

func TestJobMachinePoolClaim(t *testing.T) {
	host := &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: "host21", Namespace: ctNS},
		Spec: v1alpha1.JobHostSpec{
			FailureDomain: "dc-h",
			Addresses:     []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.21"}},
		},
	}
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "a"}}
		f.jm.Spec.Create = f.jm.Spec.Create[:1]
		f.machine.Spec.FailureDomain = ""
	})
	f.pool.host = host
	f.reconcile()
	jm := f.get()
	if jm.Status.HostRef == nil || jm.Status.HostRef.Name != "host21" {
		t.Fatalf("hostRef = %v", jm.Status.HostRef)
	}
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.HostClaimedCondition, metav1.ConditionTrue, v1alpha1.HostClaimedReason)
	if len(jm.Status.Addresses) != 1 || jm.Status.Addresses[0].Address != "10.0.0.21" {
		t.Fatalf("addresses not defaulted from the host: %v", jm.Status.Addresses)
	}
	if jm.Status.FailureDomain != "dc-h" {
		t.Fatalf("failureDomain = %q", jm.Status.FailureDomain)
	}
	if len(f.runner.requests) != 1 || f.runner.requests[0].Host == nil || f.runner.requests[0].Host.Name != "host21" {
		t.Fatalf("host not passed to the engine: %+v", f.runner.requests)
	}
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)
}

func TestJobMachinePoolStepOutputOverridesHostDefaults(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
	})
	f.pool.host = &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: ctNS},
		Spec:       v1alpha1.JobHostSpec{Addresses: []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.1"}}},
	}
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Done: true, Statuses: req.Statuses, Completed: []engine.CompletedStep{{Name: "order", Output: engine.StepOutput{
			Addresses: []clusterv1.MachineAddress{{Type: clusterv1.MachineExternalIP, Address: "1.2.3.4"}},
		}}}}, nil
	}
	f.reconcile()
	jm := f.get()
	if len(jm.Status.Addresses) != 1 || jm.Status.Addresses[0].Address != "1.2.3.4" {
		t.Fatalf("addresses = %v", jm.Status.Addresses)
	}
}

func TestJobMachinePoolNoAvailableHost(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
	})
	f.pool.claimErr = pool.ErrNoAvailableHost
	res := f.reconcile()
	if res.RequeueAfter != noHostRequeueInterval || noHostRequeueInterval != 30*time.Second {
		t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.HostClaimedCondition, metav1.ConditionFalse, v1alpha1.NoAvailableHostReason)
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.NoAvailableHostReason)
	if len(f.runner.calls) != 0 {
		t.Fatalf("engine called without host: %v", f.runner.calls)
	}
}

func TestJobMachinePoolClaimError(t *testing.T) {
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
	})
	f.pool.claimErr = errors.New("boom")
	if _, err := f.r.Reconcile(context.Background(), ctRequest("m1")); err == nil {
		t.Fatal("expected the claim error")
	}
}

func TestJobMachinePause(t *testing.T) {
	t.Run("annotation", func(t *testing.T) {
		f := newJMFixture(t, func(f *jmFixture) { f.jm.Annotations = map[string]string{clusterv1.PausedAnnotation: ""} })
		f.reconcile()
		f.reconcile()
		jm := f.get()
		ctExpectCondition(t, jm.Status.Conditions, clusterv1.PausedCondition, metav1.ConditionTrue, clusterv1.PausedReason)
		if len(f.runner.calls) != 0 {
			t.Fatalf("paused object reconciled: %v", f.runner.calls)
		}
	})
	t.Run("cluster", func(t *testing.T) {
		f := newJMFixture(t, func(f *jmFixture) { f.cluster.Spec.Paused = ptr.To(true) })
		f.reconcile()
		ctExpectCondition(t, f.get().Status.Conditions, clusterv1.PausedCondition, metav1.ConditionTrue, clusterv1.PausedReason)
		if len(f.runner.calls) != 0 {
			t.Fatalf("paused object reconciled: %v", f.runner.calls)
		}
	})
	t.Run("deletion waits for unpause", func(t *testing.T) {
		f := newJMFixture(t, func(f *jmFixture) {
			f.jm.Finalizers = []string{v1alpha1.JobMachineFinalizer}
			f.cluster.Spec.Paused = ptr.To(true)
		})
		f.markDeleting()
		f.reconcile()
		if len(f.runner.calls) != 0 || len(f.pool.calls) != 0 {
			t.Fatalf("deletion ran while paused: %v %v", f.runner.calls, f.pool.calls)
		}
		if f.gone() {
			t.Fatal("finalizer removed while paused")
		}

		cluster := &clusterv1.Cluster{}
		if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: ctNS, Name: "c1"}, cluster); err != nil {
			t.Fatal(err)
		}
		cluster.Spec.Paused = nil
		if err := f.c.Update(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		f.reconcile()
		f.reconcile()
		if !f.gone() {
			t.Fatalf("not deleted after unpause; calls=%v", f.runner.calls)
		}
	})
}

func deletionFixture(t *testing.T, mutate func(f *jmFixture)) *jmFixture {
	return newJMFixture(t, func(f *jmFixture) {
		f.jm.Finalizers = []string{v1alpha1.JobMachineFinalizer}
		if mutate != nil {
			mutate(f)
		}
	})
}

func TestJobMachineDeleteOrderingPool(t *testing.T) {
	host := &v1alpha1.JobHost{ObjectMeta: metav1.ObjectMeta{Name: "host21", Namespace: ctNS}}
	f := deletionFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
		f.jm.Spec.State = &v1alpha1.StateSpec{Size: *ctQuantity("1Mi")}
		f.jm.Status.HostRef = &corev1.LocalObjectReference{Name: "host21"}
		f.jm.Status.StatePVC = "m1-state"
		// create is not finished: it must be cancelled.
		f.jm.Status.Steps = []v1alpha1.StepStatus{{Name: "order", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepRunning}}
	})
	f.pool.getHost = host
	f.markDeleting()

	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Done: true, Statuses: req.Statuses}, nil
	}
	f.reconcile()

	want := []string{"cancel:create", "reconcile:delete", "deletePVC"}
	if !slices.Equal(f.runner.calls, want) {
		t.Fatalf("engine calls = %v, want %v", f.runner.calls, want)
	}
	wantPool := []string{"markReleasing", "get", "release:true"}
	if !slices.Equal(f.pool.calls, wantPool) {
		t.Fatalf("pool calls = %v, want %v", f.pool.calls, wantPool)
	}
	req := f.runner.requests[0]
	if req.Stage != v1alpha1.DeleteStage || req.Host == nil || req.Host.Name != "host21" || req.StatePVCName != "m1-state" || req.BootstrapSecretName != "" {
		t.Fatalf("bad delete request: %+v", req)
	}
	if !f.gone() {
		t.Fatal("finalizer not removed")
	}
}

func TestJobMachineDeleteRunsInOrder(t *testing.T) {
	// Cross-component ordering: cancel < markReleasing < delete steps < release < deletePVC.
	var order []string
	host := &v1alpha1.JobHost{ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: ctNS}}
	f := deletionFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
		f.jm.Status.HostRef = &corev1.LocalObjectReference{Name: "h"}
	})
	f.pool.getHost = host
	rec := &orderRecorder{fakeRunner: f.runner, fakePool: f.pool, order: &order}
	f.r.Steps = rec
	f.r.Pool = rec
	f.markDeleting()
	f.reconcile()
	want := []string{"cancel:create", "markReleasing", "reconcile:delete", "release:true", "deletePVC"}
	var got []string
	for _, o := range order {
		if o != "get" {
			got = append(got, o)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// orderRecorder records the calls of the runner and the pool in one sequence.
type orderRecorder struct {
	*fakeRunner
	*fakePool
	order *[]string
}

func (o *orderRecorder) Reconcile(ctx context.Context, req engine.Request) (engine.Result, error) {
	*o.order = append(*o.order, "reconcile:"+string(req.Stage))
	return o.fakeRunner.Reconcile(ctx, req)
}
func (o *orderRecorder) Cancel(ctx context.Context, owner client.Object, stage v1alpha1.StepStage) error {
	*o.order = append(*o.order, "cancel:"+string(stage))
	return o.fakeRunner.Cancel(ctx, owner, stage)
}
func (o *orderRecorder) EnsureStatePVC(ctx context.Context, owner client.Object, s engine.StateRequest) (string, error) {
	return o.fakeRunner.EnsureStatePVC(ctx, owner, s)
}
func (o *orderRecorder) DeleteStatePVC(ctx context.Context, owner client.Object) error {
	*o.order = append(*o.order, "deletePVC")
	return o.fakeRunner.DeleteStatePVC(ctx, owner)
}
func (o *orderRecorder) Get(ctx context.Context, m *v1alpha1.JobMachine) (*v1alpha1.JobHost, error) {
	*o.order = append(*o.order, "get")
	return o.fakePool.Get(ctx, m)
}
func (o *orderRecorder) Claim(ctx context.Context, m *v1alpha1.JobMachine) (*v1alpha1.JobHost, error) {
	return o.fakePool.Claim(ctx, m)
}
func (o *orderRecorder) MarkReleasing(ctx context.Context, m *v1alpha1.JobMachine) error {
	*o.order = append(*o.order, "markReleasing")
	return o.fakePool.MarkReleasing(ctx, m)
}
func (o *orderRecorder) Release(ctx context.Context, m *v1alpha1.JobMachine, success bool, msg string) error {
	*o.order = append(*o.order, "release:"+map[bool]string{true: "true", false: "false"}[success])
	return o.fakePool.Release(ctx, m, success, msg)
}

func TestJobMachineDeleteDynamicNoCancelAfterProvisioned(t *testing.T) {
	f := deletionFixture(t, func(f *jmFixture) {
		f.jm.Status.Initialization.Provisioned = ptr.To(true)
		// The cluster infrastructure is not required to delete.
		f.cluster = ctCluster("c1", false)
	})
	f.markDeleting()
	f.reconcile()
	want := []string{"reconcile:delete", "deletePVC"}
	if !slices.Equal(f.runner.calls, want) {
		t.Fatalf("calls = %v, want %v", f.runner.calls, want)
	}
	if len(f.pool.calls) != 0 {
		t.Fatalf("pool used in dynamic mode: %v", f.pool.calls)
	}
	if !f.gone() {
		t.Fatal("finalizer not removed")
	}
}

func TestJobMachineDeleteRunning(t *testing.T) {
	f := deletionFixture(t, nil)
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Running: true, RunningStep: "decommission", Statuses: req.Statuses}, nil
	}
	f.markDeleting()
	res := f.reconcile()
	if res.RequeueAfter != stepRequeueInterval {
		t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
	jm := f.get()
	c := ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.DeletingReason)
	if !strings.Contains(c.Message, "decommission") {
		t.Fatalf("message = %q", c.Message)
	}
	if slices.Contains(f.runner.calls, "deletePVC") || len(jm.Finalizers) != 1 {
		t.Fatalf("deleted too early: %v %v", f.runner.calls, jm.Finalizers)
	}
}

func TestJobMachineDeleteStepFailedPoolQuarantines(t *testing.T) {
	f := deletionFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
		f.jm.Status.HostRef = &corev1.LocalObjectReference{Name: "h"}
		f.jm.Status.Initialization.Provisioned = ptr.To(true)
	})
	f.pool.getHost = &v1alpha1.JobHost{ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: ctNS}}
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{
			Failed: true, FailedStep: "decommission", FailedJob: "m1-delete-decommission", FailedPod: "p", Statuses: req.Statuses,
		}, nil
	}
	f.markDeleting()
	f.reconcile()
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.HostClaimedCondition, metav1.ConditionFalse, v1alpha1.HostQuarantinedReason)
	if !slices.Contains(f.pool.calls, "release:false") || slices.Contains(f.pool.calls, "release:true") {
		t.Fatalf("pool calls = %v", f.pool.calls)
	}
	if len(jm.Finalizers) != 1 || slices.Contains(f.runner.calls, "deletePVC") {
		t.Fatal("machine must stay stuck in Deleting")
	}
}

func TestJobMachineDeleteStepFailedDynamic(t *testing.T) {
	f := deletionFixture(t, nil)
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Failed: true, FailedStep: "decommission", Statuses: req.Statuses}, nil
	}
	f.markDeleting()
	f.reconcile()
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	if len(jm.Finalizers) != 1 {
		t.Fatal("finalizer removed after a failure")
	}

	// A new retry annotation value resets the failed delete step.
	jm.Annotations = map[string]string{v1alpha1.RetryAnnotation: "x"}
	if err := f.c.Update(context.Background(), jm); err != nil {
		t.Fatal(err)
	}
	f.runner.reconcile = nil
	f.reconcile()
	if !f.runner.requests[1].RetryFailed {
		t.Fatal("retry not requested")
	}
	if !f.gone() {
		t.Fatal("not deleted after a successful retry")
	}
}

func TestJobMachineDeleteDelayedFailurePoolReleasesFailed(t *testing.T) {
	f := deletionFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
		f.jm.Status.HostRef = &corev1.LocalObjectReference{Name: "h"}
	})
	f.pool.getHost = &v1alpha1.JobHost{ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: ctNS}}
	f.runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{Done: true, DelayedFailure: true, Statuses: req.Statuses}, nil
	}
	f.markDeleting()
	f.reconcile()
	if !slices.Contains(f.pool.calls, "release:false") {
		t.Fatalf("pool calls = %v", f.pool.calls)
	}
	if !f.gone() {
		t.Fatal("finalizer not removed after a continueOnFailure failure")
	}
}

func TestJobMachineDeletePoolWithoutHostSkipsSteps(t *testing.T) {
	f := deletionFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
	})
	f.markDeleting()
	f.reconcile()
	if slices.Contains(f.runner.calls, "reconcile:delete") {
		t.Fatalf("delete steps ran without a host: %v", f.runner.calls)
	}
	if !f.gone() {
		t.Fatal("finalizer not removed")
	}
}

func TestJobMachineDeleteWithoutOwners(t *testing.T) {
	f := deletionFixture(t, nil)
	f.markDeleting()
	// The Machine and the Cluster are gone.
	if err := f.c.Delete(context.Background(), f.machine); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(context.Background(), f.cluster); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if !f.gone() {
		t.Fatal("deletion blocked by missing owners")
	}
	req := f.runner.requests[0]
	if req.Identity.MachineName != "m1" || req.Identity.MachineUID != "m1-uid" || req.Identity.ClusterName != "c1" || req.BootstrapSecretName != "" {
		t.Fatalf("identity = %+v bootstrap=%q", req.Identity, req.BootstrapSecretName)
	}
}

func TestJobMachineWatchFilter(t *testing.T) {
	f := newJMFixture(t, nil)
	f.r.WatchFilterValue = "mine"
	f.reconcile()
	if len(f.runner.calls) != 0 || len(f.get().Finalizers) != 0 {
		t.Fatal("object without the watch label reconciled")
	}
}

func TestJobMachineEngineError(t *testing.T) {
	f := newJMFixture(t, nil)
	f.runner.reconcile = func(int, engine.Request) (engine.Result, error) { return engine.Result{}, errors.New("api down") }
	if _, err := f.r.Reconcile(context.Background(), ctRequest("m1")); err == nil {
		t.Fatal("expected an error")
	}
	// An engine error never records a failure or provisioning.
	jm := f.get()
	if ptr.Deref(jm.Status.Initialization.Provisioned, false) {
		t.Fatal("provisioned on error")
	}
	if c := ctCondition(jm.Status.Conditions, v1alpha1.ReadyCondition); c == nil || c.Status == metav1.ConditionTrue {
		t.Fatalf("Ready = %+v", c)
	}
}
