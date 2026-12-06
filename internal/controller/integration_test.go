package controller

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// completeJob marks a Job complete and adds the Pod carrying the termination message, as the Job controller and
// the kubelet would.
func completeJob(t *testing.T, c client.Client, name, message string) {
	t.Helper()
	ctx := context.Background()
	job := &batchv1.Job{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ctNS, Name: name}, job); err != nil {
		t.Fatalf("job %s: %v", name, err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: ctNS, Labels: map[string]string{"job-name": name}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
		}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

func jobExists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ctNS, Name: name}, &batchv1.Job{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// TestJobMachinePoolLifecycleWithRealEngineAndPool drives a pool-mode JobMachine through creation and deletion with the
// real engine.Runner and pool.Claimer on a fake client.
func TestJobMachinePoolLifecycleWithRealEngineAndPool(t *testing.T) {
	inline := func(name string) v1alpha1.Step {
		return v1alpha1.Step{Name: name, Job: &batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
		}}}}
	}
	host := &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: "host21", Namespace: ctNS, Labels: map[string]string{"pool": "a"}},
		Spec: v1alpha1.JobHostSpec{
			FailureDomain: "dc-h",
			Addresses:     []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.21"}},
			Capacity:      &v1alpha1.HostCapacity{CPU: ctQuantity("8"), Memory: ctQuantity("32Gi")},
		},
	}
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "a"}}
		f.jm.Spec.Resources = &v1alpha1.MachineSizing{CPU: ctQuantity("4")}
		f.jm.Spec.State = &v1alpha1.StateSpec{Size: *ctQuantity("100Mi")}
		f.jm.Spec.Create = []v1alpha1.Step{inline("configure")}
		f.jm.Spec.Delete = []v1alpha1.Step{inline("reset")}
	})
	if err := f.c.Create(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	f.r.Steps, f.r.Pool = nil, nil // use the defaults: engine.Runner and pool.Claimer

	getHost := func() *v1alpha1.JobHost {
		h := &v1alpha1.JobHost{}
		if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(host), h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	// Create.
	f.reconcile()
	if h := getHost(); h.Status.Phase != v1alpha1.HostClaimed || h.Status.ClaimRef == nil || h.Status.ClaimRef.Name != "m1" {
		t.Fatalf("host not claimed: %+v", h.Status)
	}
	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason)
	if !jobExists(t, f.c, "m1-create-configure") || jm.Status.StatePVC != "m1-state" {
		t.Fatalf("job or PVC missing: statePVC=%q", jm.Status.StatePVC)
	}
	completeJob(t, f.c, "m1-create-configure", `{"outputs":{"k":"v"}}`)
	f.reconcile()
	jm = f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)
	if !ptr.Deref(jm.Status.Initialization.Provisioned, false) || jm.Spec.ProviderID != "job://default/m1" ||
		jm.Status.Outputs["configure"]["k"] != "v" || len(jm.Status.Addresses) != 1 || jm.Status.HostRef.Name != "host21" {
		t.Fatalf("unexpected status: spec.providerID=%q status=%+v", jm.Spec.ProviderID, jm.Status)
	}

	// Delete.
	f.markDeleting()
	f.reconcile()
	if h := getHost(); h.Status.Phase != v1alpha1.HostReleasing {
		t.Fatalf("host phase = %s, want Releasing", h.Status.Phase)
	}
	if !jobExists(t, f.c, "m1-delete-reset") {
		t.Fatal("delete job not created")
	}
	if f.gone() {
		t.Fatal("deleted before the reset finished")
	}
	completeJob(t, f.c, "m1-delete-reset", "")
	f.reconcile()
	if !f.gone() {
		t.Fatalf("finalizer not removed: %+v", f.get().Status.Conditions)
	}
	if h := getHost(); h.Status.Phase != v1alpha1.HostAvailable || h.Status.ClaimRef != nil {
		t.Fatalf("host not released: %+v", h.Status)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: ctNS, Name: "m1-state"}, pvc); !apierrors.IsNotFound(err) {
		t.Fatalf("state PVC not deleted: %v", err)
	}
}

// TestJobMachineFailedResetQuarantinesWithRealEngineAndPool covers a failed reset in pool mode.
func TestJobMachineFailedResetQuarantinesWithRealEngineAndPool(t *testing.T) {
	host := &v1alpha1.JobHost{ObjectMeta: metav1.ObjectMeta{Name: "h", Namespace: ctNS}, Status: v1alpha1.JobHostStatus{
		Phase: v1alpha1.HostClaimed, ClaimRef: &v1alpha1.HostClaimRef{Name: "m1", UID: "m1-jm-uid"},
	}}
	f := newJMFixture(t, func(f *jmFixture) {
		f.jm.Finalizers = []string{v1alpha1.JobMachineFinalizer}
		f.jm.Spec.Flavor = ""
		f.jm.Spec.HostSelector = &metav1.LabelSelector{}
		f.jm.Spec.Create = nil
		f.jm.Spec.Delete = []v1alpha1.Step{{Name: "reset", Job: &batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
		}}}}}
		f.jm.Status.Initialization.Provisioned = ptr.To(true)
		f.jm.Status.HostRef = &corev1.LocalObjectReference{Name: "h"}
	})
	if err := f.c.Create(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	f.r.Steps, f.r.Pool = nil, nil
	f.markDeleting()
	f.reconcile()

	job := &batchv1.Job{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: ctNS, Name: "m1-delete-reset"}, job); err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(time.Now())
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", LastTransitionTime: now}}
	if err := f.c.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	f.reconcile()

	jm := f.get()
	ctExpectCondition(t, jm.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason)
	h := &v1alpha1.JobHost{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(host), h); err != nil {
		t.Fatal(err)
	}
	if h.Status.Phase != v1alpha1.HostQuarantined {
		t.Fatalf("host phase = %s, want Quarantined", h.Status.Phase)
	}
	if len(jm.Finalizers) != 1 {
		t.Fatal("machine must stay in Deleting")
	}
}
