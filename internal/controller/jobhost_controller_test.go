package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

const hostTestNS = "default"

func newHostReconciler(t *testing.T, objs ...client.Object) *JobHostReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.JobHost{}, &v1alpha1.JobMachine{}).
		WithObjects(objs...).Build()
	return &JobHostReconciler{Client: c, Scheme: scheme, APIReader: c}
}

func jobHost(name string, phase v1alpha1.HostPhase, claim *v1alpha1.HostClaimRef) *v1alpha1.JobHost {
	return &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hostTestNS},
		Status:     v1alpha1.JobHostStatus{Phase: phase, ClaimRef: claim},
	}
}

func jobMachine(name, uid string) *v1alpha1.JobMachine {
	return &v1alpha1.JobMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hostTestNS, UID: types.UID(uid)}}
}

func reconcileHost(t *testing.T, r *JobHostReconciler, name string) *v1alpha1.JobHost {
	t.Helper()
	key := client.ObjectKey{Namespace: hostTestNS, Name: name}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("unexpected requeue: %+v", res)
	}
	h := &v1alpha1.JobHost{}
	if err := r.Get(context.Background(), key, h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestJobHostDefaultsPhase(t *testing.T) {
	r := newHostReconciler(t, jobHost("h1", "", nil))
	if h := reconcileHost(t, r, "h1"); h.Status.Phase != v1alpha1.HostAvailable {
		t.Fatalf("phase = %q", h.Status.Phase)
	}
}

func TestJobHostNotFound(t *testing.T) {
	r := newHostReconciler(t)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: hostTestNS, Name: "nope"}}); err != nil {
		t.Fatal(err)
	}
}

func TestJobHostLeavesAvailableAndQuarantinedAlone(t *testing.T) {
	q := jobHost("q", v1alpha1.HostQuarantined, nil)
	q.Status.Message = "manual"
	r := newHostReconciler(t, jobHost("a", v1alpha1.HostAvailable, nil), q)
	if h := reconcileHost(t, r, "a"); h.Status.Phase != v1alpha1.HostAvailable {
		t.Fatalf("a: %+v", h.Status)
	}
	if h := reconcileHost(t, r, "q"); h.Status.Phase != v1alpha1.HostQuarantined || h.Status.Message != "manual" {
		t.Fatalf("q: %+v", h.Status)
	}
}

func TestJobHostKeepsValidClaims(t *testing.T) {
	r := newHostReconciler(t,
		jobMachine("m1", "uid-1"), jobMachine("m2", "uid-2"),
		jobHost("claimed", v1alpha1.HostClaimed, &v1alpha1.HostClaimRef{Name: "m1", UID: "uid-1"}),
		jobHost("releasing", v1alpha1.HostReleasing, &v1alpha1.HostClaimRef{Name: "m2", UID: "uid-2"}),
	)
	if h := reconcileHost(t, r, "claimed"); h.Status.Phase != v1alpha1.HostClaimed {
		t.Fatalf("claimed: %+v", h.Status)
	}
	if h := reconcileHost(t, r, "releasing"); h.Status.Phase != v1alpha1.HostReleasing {
		t.Fatalf("releasing: %+v", h.Status)
	}
}

func TestJobHostQuarantinesStaleClaims(t *testing.T) {
	r := newHostReconciler(t,
		jobMachine("replaced", "new-uid"),
		jobHost("gone", v1alpha1.HostClaimed, &v1alpha1.HostClaimRef{Name: "missing", UID: "uid-x"}),
		jobHost("gone-releasing", v1alpha1.HostReleasing, &v1alpha1.HostClaimRef{Name: "missing", UID: "uid-x"}),
		jobHost("other-uid", v1alpha1.HostClaimed, &v1alpha1.HostClaimRef{Name: "replaced", UID: "old-uid"}),
		jobHost("no-ref", v1alpha1.HostClaimed, nil),
	)
	for name, machine := range map[string]string{"gone": "missing", "gone-releasing": "missing", "other-uid": "replaced"} {
		h := reconcileHost(t, r, name)
		want := "claiming JobMachine " + machine + " disappeared; manual cleanup required"
		if h.Status.Phase != v1alpha1.HostQuarantined || h.Status.Message != want {
			t.Fatalf("%s: %+v", name, h.Status)
		}
		if h.Status.ClaimRef == nil || h.Status.ClaimRef.Name != machine {
			t.Fatalf("%s: claimRef must be kept for diagnosis: %+v", name, h.Status.ClaimRef)
		}
	}
	if h := reconcileHost(t, r, "no-ref"); h.Status.Phase != v1alpha1.HostQuarantined {
		t.Fatalf("no-ref: %+v", h.Status)
	}
	// Quarantine sticks, even if a machine with the same name comes back.
	if err := r.Create(context.Background(), jobMachine("missing", "uid-x")); err != nil {
		t.Fatal(err)
	}
	if h := reconcileHost(t, r, "gone"); h.Status.Phase != v1alpha1.HostQuarantined {
		t.Fatalf("gone: %+v", h.Status)
	}
}

func TestJobMachineToJobHosts(t *testing.T) {
	other := jobHost("other-ns", v1alpha1.HostClaimed, &v1alpha1.HostClaimRef{Name: "m1", UID: "u"})
	other.Namespace = "elsewhere"
	r := newHostReconciler(t,
		jobHost("h1", v1alpha1.HostClaimed, &v1alpha1.HostClaimRef{Name: "m1", UID: "u"}),
		jobHost("h2", v1alpha1.HostReleasing, &v1alpha1.HostClaimRef{Name: "m1", UID: "u"}),
		jobHost("h3", v1alpha1.HostClaimed, &v1alpha1.HostClaimRef{Name: "m2", UID: "v"}),
		jobHost("h4", v1alpha1.HostAvailable, nil),
		other,
	)
	reqs := r.jobMachineToJobHosts(context.Background(), jobMachine("m1", "u"))
	got := map[string]bool{}
	for _, req := range reqs {
		got[req.Namespace+"/"+req.Name] = true
	}
	if len(reqs) != 2 || !got["default/h1"] || !got["default/h2"] {
		t.Fatalf("got %v", reqs)
	}
}
