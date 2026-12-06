package controller

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
)

const ctNS = "default"

func ctScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, clusterv1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func ctClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(ctScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.JobMachine{}, &v1alpha1.JobCluster{}, &v1alpha1.JobMachineTemplate{}, &v1alpha1.JobHost{}).
		Build()
}

func ctCondition(conds []metav1.Condition, t string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

func ctExpectCondition(t *testing.T, conds []metav1.Condition, condType string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	c := ctCondition(conds, condType)
	if c == nil {
		t.Fatalf("condition %s not found in %+v", condType, conds)
	}
	if c.Status != status || c.Reason != reason {
		t.Fatalf("condition %s = %s/%s (%s), want %s/%s", condType, c.Status, c.Reason, c.Message, status, reason)
	}
	return c
}

// fakeRunner implements StepRunner. It records the calls in order.
type fakeRunner struct {
	calls    []string
	requests []engine.Request

	// reconcile decides the result of a Reconcile call. The default returns Done with the statuses unchanged.
	reconcile func(call int, req engine.Request) (engine.Result, error)
	cancelErr error
	pvcName   string
	pvcErr    error
	delPVCErr error
}

func (f *fakeRunner) Reconcile(_ context.Context, req engine.Request) (engine.Result, error) {
	f.calls = append(f.calls, "reconcile:"+string(req.Stage))
	f.requests = append(f.requests, req)
	if f.reconcile != nil {
		return f.reconcile(len(f.requests)-1, req)
	}
	return engine.Result{Done: true, Statuses: req.Statuses}, nil
}

func (f *fakeRunner) Cancel(_ context.Context, _ client.Object, stage v1alpha1.StepStage) error {
	f.calls = append(f.calls, "cancel:"+string(stage))
	return f.cancelErr
}

func (f *fakeRunner) EnsureStatePVC(_ context.Context, owner client.Object, _ engine.StateRequest) (string, error) {
	f.calls = append(f.calls, "ensurePVC")
	if f.pvcErr != nil {
		return "", f.pvcErr
	}
	if f.pvcName != "" {
		return f.pvcName, nil
	}
	return owner.GetName() + "-state", nil
}

func (f *fakeRunner) DeleteStatePVC(_ context.Context, _ client.Object) error {
	f.calls = append(f.calls, "deletePVC")
	return f.delPVCErr
}

// fakePool implements HostPool.
type fakePool struct {
	calls []string

	host     *v1alpha1.JobHost
	claimErr error
	// getHost is returned by Get (the host currently held by the machine).
	getHost *v1alpha1.JobHost
}

func (f *fakePool) Get(_ context.Context, _ *v1alpha1.JobMachine) (*v1alpha1.JobHost, error) {
	f.calls = append(f.calls, "get")
	return f.getHost, nil
}

func (f *fakePool) Claim(_ context.Context, _ *v1alpha1.JobMachine) (*v1alpha1.JobHost, error) {
	f.calls = append(f.calls, "claim")
	return f.host, f.claimErr
}

func (f *fakePool) MarkReleasing(_ context.Context, _ *v1alpha1.JobMachine) error {
	f.calls = append(f.calls, "markReleasing")
	return nil
}

func (f *fakePool) Release(_ context.Context, _ *v1alpha1.JobMachine, success bool, _ string) error {
	f.calls = append(f.calls, fmt.Sprintf("release:%t", success))
	return nil
}

func ctCluster(name string, provisioned bool) *clusterv1.Cluster {
	c := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ctNS, UID: types.UID("cluster-uid")}}
	if provisioned {
		c.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	}
	return c
}

func ctMachine(name, cluster string, bootstrap *string, controlPlane bool) *clusterv1.Machine {
	m := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: ctNS, UID: types.UID(name + "-uid"),
		Labels: map[string]string{clusterv1.ClusterNameLabel: cluster},
	}}
	m.Spec.ClusterName = cluster
	m.Spec.Bootstrap.DataSecretName = bootstrap
	m.Spec.FailureDomain = "dc-a"
	if controlPlane {
		m.Labels[clusterv1.MachineControlPlaneLabel] = ""
	}
	return m
}

func ctJobMachine(name string, machine *clusterv1.Machine) *v1alpha1.JobMachine {
	jm := &v1alpha1.JobMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ctNS, UID: types.UID(name + "-jm-uid"),
			Labels: map[string]string{clusterv1.ClusterNameLabel: "c1"},
		},
		Spec: v1alpha1.JobMachineSpec{
			Flavor: "medium",
			Create: []v1alpha1.Step{{Name: "order", TemplateRef: &corev1.LocalObjectReference{Name: "t"}}},
			Delete: []v1alpha1.Step{{Name: "decommission", TemplateRef: &corev1.LocalObjectReference{Name: "t"}}},
		},
	}
	if machine != nil {
		jm.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: machine.Name, UID: machine.UID,
		}}
	}
	return jm
}

func ctQuantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func ctRequest(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ctNS, Name: name}}
}

func ctSetNotPaused(obj conditions.Setter) {
	if conditions.Get(obj, clusterv1.PausedCondition) == nil {
		conditions.Set(obj, metav1.Condition{Type: clusterv1.PausedCondition, Status: metav1.ConditionFalse, Reason: clusterv1.NotPausedReason})
	}
}
