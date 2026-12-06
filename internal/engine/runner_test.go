package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

const (
	create = v1alpha1.CreateStage
	del    = v1alpha1.DeleteStage
)

func TestParseOutput(t *testing.T) {
	for _, empty := range []string{"", "  \n"} {
		out, err := ParseOutput(empty)
		if err != nil || out.ProviderID != "" || out.Outputs != nil {
			t.Fatalf("empty message: %+v, %v", out, err)
		}
	}
	out, err := ParseOutput(`{
		"providerID": "x://1",
		"addresses": [{"type": "InternalIP", "address": "10.1.2.3"}],
		"failureDomain": "dc-a",
		"resources": {"cpu": "4", "memory": "16Gi", "disk": "80Gi"},
		"outputs": {"vmId": "1234"},
		"controlPlaneEndpoint": {"host": "10.0.0.5", "port": 6443},
		"failureDomains": [{"name": "dc-a", "controlPlane": true}]
	}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.ProviderID != "x://1" || out.FailureDomain != "dc-a" || out.Outputs["vmId"] != "1234" ||
		len(out.Addresses) != 1 || out.Addresses[0].Address != "10.1.2.3" ||
		out.Resources == nil || out.Resources.Memory.String() != "16Gi" ||
		out.ControlPlaneEndpoint == nil || out.ControlPlaneEndpoint.Port != 6443 || len(out.FailureDomains) != 1 {
		t.Fatalf("out = %+v", out)
	}
	for _, bad := range []string{"not json", `{"outputs": `, `[1,2]`, `{"outputs": {"a": 1}}`} {
		if _, err := ParseOutput(bad); err == nil {
			t.Errorf("expected an error for %q", bad)
		}
	}
}

func TestEmptyStepsAreDone(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	res := e.reconcile(e.request(create, nil, nil, nil))
	if !res.Done || res.Failed || res.Running {
		t.Fatalf("res = %+v", res)
	}
}

func TestSequentialSteps(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("order-vm"), inlineStep("configure")}
	ctx := context.Background()

	// 1. First call creates only the first Job.
	res := e.reconcile(e.request(create, steps, nil, nil))
	if res.Done || !res.Running || res.RunningStep != "order-vm" || res.Failed {
		t.Fatalf("res = %+v", res)
	}
	if e.jobExists("m-1-create-configure") {
		t.Fatal("second job must not exist yet")
	}
	st := findStatus(t, res.Statuses, create, "order-vm")
	if st.Phase != v1alpha1.StepRunning || st.JobName != "m-1-create-order-vm" || st.Attempts != 1 || st.StartTime == nil {
		t.Fatalf("status = %+v", st)
	}
	if findStatus(t, res.Statuses, create, "configure").Phase != v1alpha1.StepPending {
		t.Fatalf("statuses = %+v", res.Statuses)
	}

	// 2. Still running: nothing changes, nothing new is created.
	res2 := e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res2.Running || res2.RunningStep != "order-vm" || len(res2.Completed) != 0 {
		t.Fatalf("res2 = %+v", res2)
	}
	if got := findStatus(t, res2.Statuses, create, "order-vm"); got.Attempts != 1 {
		t.Fatalf("attempts = %d", got.Attempts)
	}

	// 3. The Job completes: step 1 succeeds, step 2 is created in the same call with the output injected.
	e.complete("m-1-create-order-vm")
	e.addPod("m-1-create-order-vm", "m-1-create-order-vm-abcde", "main", `{"providerID":"x://vm1","outputs":{"vmId":"1234"}}`, corev1.PodSucceeded, time.Minute)
	res3 := e.reconcile(e.request(create, steps, res2.Statuses, nil))
	if res3.Done || !res3.Running || res3.RunningStep != "configure" {
		t.Fatalf("res3 = %+v", res3)
	}
	if len(res3.Completed) != 1 || res3.Completed[0].Name != "order-vm" ||
		res3.Completed[0].Output.ProviderID != "x://vm1" || res3.Completed[0].Output.Outputs["vmId"] != "1234" {
		t.Fatalf("completed = %+v", res3.Completed)
	}
	st = findStatus(t, res3.Statuses, create, "order-vm")
	if st.Phase != v1alpha1.StepSucceeded || st.CompletionTime == nil || st.PodName != "m-1-create-order-vm-abcde" {
		t.Fatalf("status = %+v", st)
	}
	job2 := e.getJob("m-1-create-configure")
	env := envMap(job2.Spec.Template.Spec.Containers[0].Env)
	if env["CAPI_OUTPUT_ORDER_VM_VMID"] != "1234" {
		t.Fatalf("outputs of the previous step were not injected: %v", env)
	}

	// 4. The controller stores outputs in status; they are injected from Request.Outputs on later calls.
	e.complete("m-1-create-configure")
	e.addPod("m-1-create-configure", "m-1-create-configure-xyz", "main", "", corev1.PodSucceeded, time.Minute)
	res4 := e.reconcile(e.request(create, steps, res3.Statuses, map[string]map[string]string{"order-vm": {"vmId": "1234"}}))
	if !res4.Done || res4.Running || res4.Failed || len(res4.Completed) != 1 || res4.Completed[0].Name != "configure" {
		t.Fatalf("res4 = %+v", res4)
	}

	// 5. Once done, further calls are no-ops and do not create Jobs again.
	if err := e.c.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "m-1-create-order-vm", Namespace: testNS}}); err != nil {
		t.Fatal(err)
	}
	res5 := e.reconcile(e.request(create, steps, res4.Statuses, nil))
	if !res5.Done || len(res5.Completed) != 0 || e.jobExists("m-1-create-order-vm") {
		t.Fatalf("res5 = %+v (job recreated: %v)", res5, e.jobExists("m-1-create-order-vm"))
	}
}

func TestSucceededStepsInStatusAreNeverRerun(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a"), inlineStep("b")}
	statuses := []v1alpha1.StepStatus{{Name: "a", Stage: create, Phase: v1alpha1.StepSucceeded, JobName: "m-1-create-a", Attempts: 1}}
	res := e.reconcile(e.request(create, steps, statuses, nil))
	if e.jobExists("m-1-create-a") {
		t.Fatal("a succeeded step must not get a new Job")
	}
	if !e.jobExists("m-1-create-b") || res.RunningStep != "b" {
		t.Fatalf("res = %+v", res)
	}
}

func TestOutputContainerSelection(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("s", "main", "reporter")
	step.OutputContainer = "reporter"
	steps := []v1alpha1.Step{step}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.complete("m-1-create-s")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: testNS, Labels: map[string]string{"job-name": "m-1-create-s"}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: `{"outputs":{"from":"main"}}`}}},
			{Name: "reporter", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: `{"outputs":{"from":"reporter"}}`}}},
		}},
	}
	if err := e.c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if len(res.Completed) != 1 || res.Completed[0].Output.Outputs["from"] != "reporter" {
		t.Fatalf("res = %+v", res)
	}

	// Default: the first container of the pod spec.
	e2 := newEnv(t, newMachine("m-2"))
	steps2 := []v1alpha1.Step{inlineStep("s", "first", "second")}
	r2 := e2.reconcile(e2.request(create, steps2, nil, nil))
	e2.complete("m-2-create-s")
	e2.addPod("m-2-create-s", "p", "second", `{"outputs":{"from":"second"}}`, corev1.PodSucceeded, 0)
	pod2 := &corev1.Pod{}
	if err := e2.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "p"}, pod2); err != nil {
		t.Fatal(err)
	}
	pod2.Status.ContainerStatuses = append([]corev1.ContainerStatus{
		{Name: "first", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
	}, pod2.Status.ContainerStatuses...)
	if err := e2.c.Status().Update(context.Background(), pod2); err != nil {
		t.Fatal(err)
	}
	r2 = e2.reconcile(e2.request(create, steps2, r2.Statuses, nil))
	if !r2.Done || len(r2.Completed[0].Output.Outputs) != 0 {
		t.Fatalf("only the first container is read by default: %+v", r2)
	}
}

func TestMostRelevantPodIsUsed(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("s")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.complete("m-1-create-s")
	e.addPod("m-1-create-s", "failed-pod", "main", `{"outputs":{"v":"failed"}}`, corev1.PodFailed, time.Minute)
	e.addPod("m-1-create-s", "ok-pod", "main", `{"outputs":{"v":"ok"}}`, corev1.PodSucceeded, 2*time.Minute)
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if res.Completed[0].Output.Outputs["v"] != "ok" || findStatus(t, res.Statuses, create, "s").PodName != "ok-pod" {
		t.Fatalf("res = %+v", res)
	}
}

func TestInvalidOutputFailsStep(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("s"), inlineStep("next")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.complete("m-1-create-s")
	e.addPod("m-1-create-s", "p", "main", "oops not json", corev1.PodSucceeded, 0)
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Failed || res.FailedStep != "s" || !strings.Contains(res.Message, "invalid step output") || len(res.Completed) != 0 {
		t.Fatalf("res = %+v", res)
	}
	if st := findStatus(t, res.Statuses, create, "s"); st.Phase != v1alpha1.StepFailed || st.Message == "" {
		t.Fatalf("status = %+v", st)
	}
	if e.jobExists("m-1-create-next") {
		t.Fatal("next step must not start")
	}
}

func TestCompleteJobWithoutPodFailsStep(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("s")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.complete("m-1-create-s")
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Failed || !strings.Contains(res.Message, "pod was not found") {
		t.Fatalf("res = %+v", res)
	}
}

func TestCompleteJobWaitsForTheOutputToBeObserved(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("s")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.complete("m-1-create-s")

	// The Job is Complete but the cached pod does not show the container as terminated yet.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: testNS, Labels: map[string]string{"job-name": "m-1-create-s"}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "main", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}},
	}
	if err := e.c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if res.Done || res.Failed || !res.Running || res.RunningStep != "s" || len(res.Completed) != 0 {
		t.Fatalf("a step must not succeed before its output is observed: %+v", res)
	}
	if st := findStatus(t, res.Statuses, create, "s"); st.Phase != v1alpha1.StepRunning || st.CompletionTime != nil {
		t.Fatalf("status = %+v", st)
	}

	// Once the pod status catches up, the output is read.
	pod.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{
		{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: `{"providerID":"x://vm1"}`}}},
	}}
	if err := e.c.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Done || len(res.Completed) != 1 || res.Completed[0].Output.ProviderID != "x://vm1" {
		t.Fatalf("res = %+v", res)
	}
}

func TestFailedStepStopsStage(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a"), inlineStep("b")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.fail("m-1-create-a")
	e.addPod("m-1-create-a", "pod-a", "main", "", corev1.PodFailed, 0)

	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Failed || res.Done || res.Running || res.FailedStep != "a" || res.FailedJob != "m-1-create-a" || res.FailedPod != "pod-a" {
		t.Fatalf("res = %+v", res)
	}
	if !strings.Contains(res.Message, "BackoffLimitExceeded") || !strings.Contains(res.Message, "backoff limit") {
		t.Fatalf("message = %q", res.Message)
	}
	if st := findStatus(t, res.Statuses, create, "a"); st.Phase != v1alpha1.StepFailed || st.PodName != "pod-a" || st.CompletionTime == nil {
		t.Fatalf("status = %+v", st)
	}
	if e.jobExists("m-1-create-b") {
		t.Fatal("step b must not start after a failure")
	}

	// A failed step stays failed on the next calls, with the same details, without a new Job.
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Failed || res.FailedStep != "a" || res.FailedPod != "pod-a" || res.FailedJob != "m-1-create-a" || res.Message == "" {
		t.Fatalf("res = %+v", res)
	}
	if got := findStatus(t, res.Statuses, create, "a"); got.Attempts != 1 {
		t.Fatalf("attempts = %d", got.Attempts)
	}
}

func TestFailedMessageIsBounded(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.setJobCondition("m-1-create-a", batchv1.JobFailed, "DeadlineExceeded", strings.Repeat("x", 5000))
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if len(res.Message) > 2048 || len(findStatus(t, res.Statuses, create, "a").Message) > 2048 {
		t.Fatalf("message too long: %d", len(res.Message))
	}
}

func TestRetryFailedCreatesANewJob(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a"), inlineStep("b")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.fail("m-1-create-a")
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Failed {
		t.Fatalf("res = %+v", res)
	}
	old := e.getJob("m-1-create-a")
	if jobFinished(old) != "Failed" {
		t.Fatal("expected the failed job")
	}

	req := e.request(create, steps, res.Statuses, nil)
	req.RetryFailed = true
	res = e.reconcile(req)
	if res.Failed || !res.Running || res.RunningStep != "a" {
		t.Fatalf("res = %+v", res)
	}
	st := findStatus(t, res.Statuses, create, "a")
	if st.Phase != v1alpha1.StepRunning || st.Attempts != 2 || st.Message != "" || st.CompletionTime != nil {
		t.Fatalf("status = %+v", st)
	}
	fresh := e.getJob("m-1-create-a")
	if jobFinished(fresh) != "" {
		t.Fatal("the failed Job must have been replaced by a fresh one")
	}
}

func TestRetryWhileOldJobStillTerminating(t *testing.T) {
	stuck := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "m-1-create-a", Namespace: testNS, Finalizers: []string{"example.com/hold"}},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}},
	}
	e := newEnv(t, newMachine("m-1"), stuck)
	steps := []v1alpha1.Step{inlineStep("a")}
	statuses := []v1alpha1.StepStatus{{Name: "a", Stage: create, Phase: v1alpha1.StepFailed, JobName: "m-1-create-a", Attempts: 1, Message: "boom"}}
	req := e.request(create, steps, statuses, nil)
	req.RetryFailed = true

	res := e.reconcile(req)
	if res.Failed || !res.Running || res.RunningStep != "a" {
		t.Fatalf("res = %+v", res)
	}
	st := findStatus(t, res.Statuses, create, "a")
	if st.Phase != v1alpha1.StepPending || st.Attempts != 1 {
		t.Fatalf("status = %+v", st)
	}

	// Once the old Job is gone the next call creates the new one.
	var j batchv1.Job
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "m-1-create-a"}, &j); err != nil {
		t.Fatal(err)
	}
	if j.DeletionTimestamp == nil {
		t.Fatal("the old Job should be terminating")
	}
	j.Finalizers = nil
	if err := e.c.Update(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	st = findStatus(t, res.Statuses, create, "a")
	if st.Phase != v1alpha1.StepRunning || st.Attempts != 2 {
		t.Fatalf("status = %+v", st)
	}
}

func TestDeleteStageContinueOnFailure(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	first := inlineStep("reset")
	first.ContinueOnFailure = true
	steps := []v1alpha1.Step{first, inlineStep("decommission")}

	res := e.reconcile(e.request(del, steps, nil, nil))
	if res.RunningStep != "reset" {
		t.Fatalf("res = %+v", res)
	}
	e.fail("m-1-delete-reset")
	res = e.reconcile(e.request(del, steps, res.Statuses, nil))
	if res.Failed || !res.DelayedFailure || !res.Running || res.RunningStep != "decommission" {
		t.Fatalf("res = %+v", res)
	}
	if findStatus(t, res.Statuses, del, "reset").Phase != v1alpha1.StepFailed {
		t.Fatalf("statuses = %+v", res.Statuses)
	}

	e.complete("m-1-delete-decommission")
	e.addPod("m-1-delete-decommission", "p", "main", "", corev1.PodSucceeded, 0)
	res = e.reconcile(e.request(del, steps, res.Statuses, nil))
	if !res.Done || res.Failed || !res.DelayedFailure {
		t.Fatalf("res = %+v", res)
	}
}

func TestDeleteStageFailureWithoutContinueStops(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a"), inlineStep("b")}
	res := e.reconcile(e.request(del, steps, nil, nil))
	e.fail("m-1-delete-a")
	res = e.reconcile(e.request(del, steps, res.Statuses, nil))
	if !res.Failed || res.DelayedFailure || e.jobExists("m-1-delete-b") {
		t.Fatalf("res = %+v", res)
	}
}

func TestContinueOnFailureIsIgnoredInCreateStage(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	a := inlineStep("a")
	a.ContinueOnFailure = true
	steps := []v1alpha1.Step{a, inlineStep("b")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.fail("m-1-create-a")
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Failed || res.DelayedFailure || e.jobExists("m-1-create-b") {
		t.Fatalf("res = %+v", res)
	}
}

func TestDeleteStageContinueOnFailureAtTheEnd(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	last := inlineStep("only")
	last.ContinueOnFailure = true
	steps := []v1alpha1.Step{last}
	res := e.reconcile(e.request(del, steps, nil, nil))
	e.failDeadline("m-1-delete-only")
	res = e.reconcile(e.request(del, steps, res.Statuses, nil))
	if !res.Done || !res.DelayedFailure || res.Failed {
		t.Fatalf("res = %+v", res)
	}
}

func TestRecreatesJobMissingWhileRunning(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	if err := e.c.Delete(context.Background(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "m-1-create-a", Namespace: testNS}}); err != nil {
		t.Fatal(err)
	}
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Running || res.RunningStep != "a" || !e.jobExists("m-1-create-a") {
		t.Fatalf("res = %+v", res)
	}
	st := findStatus(t, res.Statuses, create, "a")
	if st.Phase != v1alpha1.StepRunning || st.Attempts != 2 {
		t.Fatalf("status = %+v", st)
	}
}

func TestAdoptsExistingJobForPendingStep(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{inlineStep("a")}
	// The Job was created by a previous call whose status patch was lost, and it has completed since.
	res := e.reconcile(e.request(create, steps, nil, nil))
	_ = res
	e.complete("m-1-create-a")
	e.addPod("m-1-create-a", "p", "main", `{"outputs":{"k":"v"}}`, corev1.PodSucceeded, 0)

	res = e.reconcile(e.request(create, steps, nil, nil))
	if !res.Done || len(res.Completed) != 1 || res.Completed[0].Output.Outputs["k"] != "v" {
		t.Fatalf("res = %+v", res)
	}
	if st := findStatus(t, res.Statuses, create, "a"); st.Phase != v1alpha1.StepSucceeded || st.Attempts != 1 {
		t.Fatalf("status = %+v", st)
	}
}

func TestMissingTemplateRefFailsStep(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	steps := []v1alpha1.Step{
		{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "ghost"}},
		inlineStep("b"),
	}
	res, err := e.r.Reconcile(context.Background(), e.request(create, steps, nil, nil))
	if err != nil {
		t.Fatalf("a missing template is not a hard error: %v", err)
	}
	if !res.Failed || res.FailedStep != "a" || !strings.Contains(res.Message, "ghost") {
		t.Fatalf("res = %+v", res)
	}
	if st := findStatus(t, res.Statuses, create, "a"); st.Phase != v1alpha1.StepFailed || !strings.Contains(st.Message, "JobTemplate") {
		t.Fatalf("status = %+v", st)
	}
	if e.jobExists("m-1-create-b") {
		t.Fatal("step b must not start")
	}

	// Once the template exists, a retry goes through.
	jt := &v1alpha1.JobTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "ghost", Namespace: testNS},
		Spec:       v1alpha1.JobTemplateSpec{Template: *inlineStep("x").Job},
	}
	if err := e.c.Create(context.Background(), jt); err != nil {
		t.Fatal(err)
	}
	req := e.request(create, steps, res.Statuses, nil)
	req.RetryFailed = true
	res = e.reconcile(req)
	if res.Failed || res.RunningStep != "a" || !e.jobExists("m-1-create-a") {
		t.Fatalf("res = %+v", res)
	}
}

func TestMissingTemplateRefWithContinueOnFailureInDelete(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	a := v1alpha1.Step{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "ghost"}, ContinueOnFailure: true}
	steps := []v1alpha1.Step{a, inlineStep("b")}
	res := e.reconcile(e.request(del, steps, nil, nil))
	if res.Failed || !res.DelayedFailure || res.RunningStep != "b" || !e.jobExists("m-1-delete-b") {
		t.Fatalf("res = %+v", res)
	}
}

func TestStatusesCarryOtherStageAndOrder(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	createStatuses := []v1alpha1.StepStatus{
		{Name: "order-vm", Stage: create, Phase: v1alpha1.StepSucceeded, JobName: "m-1-create-order-vm", Attempts: 1, PodName: "keep"},
		{Name: "configure", Stage: create, Phase: v1alpha1.StepRunning, JobName: "m-1-create-configure", Attempts: 1},
	}
	steps := []v1alpha1.Step{inlineStep("decommission")}
	res := e.reconcile(e.request(del, steps, createStatuses, nil))
	if len(res.Statuses) != 3 {
		t.Fatalf("statuses = %+v", res.Statuses)
	}
	if res.Statuses[0].Name != "order-vm" || res.Statuses[0].PodName != "keep" || res.Statuses[1].Phase != v1alpha1.StepRunning ||
		res.Statuses[2].Stage != del || res.Statuses[2].Name != "decommission" {
		t.Fatalf("statuses = %+v", res.Statuses)
	}
	// The create Job was not touched by the delete stage.
	if e.jobExists("m-1-create-configure") {
		t.Fatal("create stage must not be reconciled during the delete stage")
	}

	// Reconciling the create stage again keeps the delete statuses after the create ones.
	createSteps := []v1alpha1.Step{inlineStep("order-vm"), inlineStep("configure")}
	res2 := e.reconcile(e.request(create, createSteps, res.Statuses, nil))
	if len(res2.Statuses) != 3 || res2.Statuses[0].Stage != create || res2.Statuses[1].Stage != create || res2.Statuses[2].Stage != del {
		t.Fatalf("statuses = %+v", res2.Statuses)
	}
	if res2.Statuses[2].Phase != v1alpha1.StepRunning {
		t.Fatalf("delete status was altered: %+v", res2.Statuses[2])
	}
}

func TestJobClusterOwnerReconcile(t *testing.T) {
	e := newEnv(t, newCluster("c-1"))
	steps := []v1alpha1.Step{inlineStep("reserve-vip")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	if res.RunningStep != "reserve-vip" {
		t.Fatalf("res = %+v", res)
	}
	job := e.getJob("c-1-create-reserve-vip")
	if job.Labels[v1alpha1.ClusterObjectNameLabel] != "c-1" {
		t.Fatalf("labels = %v", job.Labels)
	}
	e.complete(job.Name)
	e.addPod(job.Name, "p", "main", `{"controlPlaneEndpoint":{"host":"10.0.0.5","port":6443}}`, corev1.PodSucceeded, 0)
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if !res.Done || res.Completed[0].Output.ControlPlaneEndpoint == nil || res.Completed[0].Output.ControlPlaneEndpoint.Host != "10.0.0.5" {
		t.Fatalf("res = %+v", res)
	}
}

func TestReconcileRequiresOwnerAndScheme(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	req := e.request(create, nil, nil, nil)
	req.Scheme = nil
	if _, err := e.r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("expected an error")
	}
	req = e.request("bogus", nil, nil, nil)
	if _, err := e.r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("expected an error for an unknown stage")
	}
}

func TestRunningStepPicksUpTimeoutAsDeadline(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("a")
	step.Timeout = &metav1.Duration{Duration: 90 * time.Second}
	e.reconcile(e.request(create, []v1alpha1.Step{step}, nil, nil))
	job := e.getJob("m-1-create-a")
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 90 {
		t.Fatalf("deadline = %v", job.Spec.ActiveDeadlineSeconds)
	}
	if ref := metav1.GetControllerOf(job); ref == nil || ref.Name != "m-1" {
		t.Fatalf("controller ref = %+v", ref)
	}
}

func TestCancel(t *testing.T) {
	owner := newMachine("m-1")
	e := newEnv(t, owner)
	steps := []v1alpha1.Step{inlineStep("a"), inlineStep("b")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	e.complete("m-1-create-a")
	e.addPod("m-1-create-a", "p", "main", "", corev1.PodSucceeded, 0)
	res = e.reconcile(e.request(create, steps, res.Statuses, nil))
	if res.RunningStep != "b" {
		t.Fatalf("res = %+v", res)
	}
	// A delete-stage Job and a Job of another machine must be left alone.
	e.reconcile(e.request(del, []v1alpha1.Step{inlineStep("d")}, nil, nil))
	other := newEnv(t, newMachine("m-2"))
	other.c = e.c
	other.r = e.r
	other.reconcile(other.request(create, []v1alpha1.Step{inlineStep("a")}, nil, nil))

	ctx := context.Background()
	if err := e.r.Cancel(ctx, owner, create); err != nil {
		t.Fatal(err)
	}
	if e.jobExists("m-1-create-b") {
		t.Fatal("the running create job must be deleted")
	}
	if !e.jobExists("m-1-create-a") {
		t.Fatal("the finished create job must be kept")
	}
	if !e.jobExists("m-1-delete-d") || !e.jobExists("m-2-create-a") {
		t.Fatal("other stage and other owners must be untouched")
	}
	// Calling it again is fine.
	if err := e.r.Cancel(ctx, owner, create); err != nil {
		t.Fatal(err)
	}
	if err := e.r.Cancel(ctx, owner, del); err != nil {
		t.Fatal(err)
	}
	if e.jobExists("m-1-delete-d") {
		t.Fatal("the delete job must be cancelled when asked")
	}
}

func TestCancelJobCluster(t *testing.T) {
	owner := newCluster("c-1")
	e := newEnv(t, owner)
	e.reconcile(e.request(create, []v1alpha1.Step{inlineStep("a")}, nil, nil))
	if err := e.r.Cancel(context.Background(), owner, create); err != nil {
		t.Fatal(err)
	}
	if e.jobExists("c-1-create-a") {
		t.Fatal("job must be deleted")
	}
}

func TestStatePVC(t *testing.T) {
	owner := newMachine("m-1")
	e := newEnv(t, owner)
	ctx := context.Background()
	sc := "fast"
	spec := StateRequest{Spec: &v1alpha1.StateSpec{Size: *q("100Mi"), StorageClassName: &sc}, Scheme: e.scheme}

	name, err := e.r.EnsureStatePVC(ctx, owner, spec)
	if err != nil || name != "m-1-state" {
		t.Fatalf("name = %q, err = %v", name, err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := e.c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "m-1-state"}, &pvc); err != nil {
		t.Fatal(err)
	}
	if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Fatalf("access modes = %v", pvc.Spec.AccessModes)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(*q("100Mi")) != 0 {
		t.Fatalf("size = %s", got.String())
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "fast" {
		t.Fatalf("storage class = %v", pvc.Spec.StorageClassName)
	}
	if pvc.Labels[v1alpha1.MachineNameLabel] != "m-1" {
		t.Fatalf("labels = %v", pvc.Labels)
	}
	if ref := metav1.GetControllerOf(&pvc); ref == nil || ref.Name != "m-1" || ref.Kind != "JobMachine" {
		t.Fatalf("controller ref = %+v", ref)
	}

	// Idempotent, and an existing PVC is not modified.
	spec2 := StateRequest{Spec: &v1alpha1.StateSpec{Size: *q("1Gi")}, Scheme: e.scheme}
	name, err = e.r.EnsureStatePVC(ctx, owner, spec2)
	if err != nil || name != "m-1-state" {
		t.Fatalf("name = %q, err = %v", name, err)
	}
	if err := e.c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "m-1-state"}, &pvc); err != nil {
		t.Fatal(err)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(*q("100Mi")) != 0 {
		t.Fatalf("PVC was modified: %s", got.String())
	}

	if err := e.r.DeleteStatePVC(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "m-1-state"}, &pvc); err == nil {
		t.Fatal("PVC should be deleted")
	}
	// Deleting a missing PVC is fine.
	if err := e.r.DeleteStatePVC(ctx, owner); err != nil {
		t.Fatal(err)
	}

	// No storage class: the default one is used.
	name, err = e.r.EnsureStatePVC(ctx, owner, spec2)
	if err != nil || name != "m-1-state" {
		t.Fatal(err)
	}
	if err := e.c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "m-1-state"}, &pvc); err != nil || pvc.Spec.StorageClassName != nil {
		t.Fatalf("pvc = %+v, err = %v", pvc.Spec, err)
	}
}

func TestStatePVCForJobCluster(t *testing.T) {
	owner := newCluster("c-1")
	e := newEnv(t, owner)
	name, err := e.r.EnsureStatePVC(context.Background(), owner, StateRequest{Spec: &v1alpha1.StateSpec{Size: *q("10Mi")}, Scheme: e.scheme})
	if err != nil || name != "c-1-state" {
		t.Fatalf("name = %q, err = %v", name, err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, &pvc); err != nil {
		t.Fatal(err)
	}
	if pvc.Labels[v1alpha1.ClusterObjectNameLabel] != "c-1" {
		t.Fatalf("labels = %v", pvc.Labels)
	}
}

func TestEnsureStatePVCValidation(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	if _, err := e.r.EnsureStatePVC(context.Background(), e.owner, StateRequest{Scheme: e.scheme}); err == nil {
		t.Fatal("expected an error without spec")
	}
	if _, err := e.r.EnsureStatePVC(context.Background(), e.owner, StateRequest{Spec: &v1alpha1.StateSpec{Size: *q("1Gi")}}); err == nil {
		t.Fatal("expected an error without scheme")
	}
}

func TestLongNamesEndToEnd(t *testing.T) {
	owner := newMachine(strings.Repeat("m", 62))
	e := newEnv(t, owner)
	steps := []v1alpha1.Step{inlineStep("a-rather-long-step-name-for-a-machine")}
	res := e.reconcile(e.request(create, steps, nil, nil))
	st := findStatus(t, res.Statuses, create, steps[0].Name)
	if len(st.JobName) > 63 {
		t.Fatalf("job name too long: %q", st.JobName)
	}
	job := e.getJob(st.JobName)
	if job.Name != JobName(owner.Name, create, steps[0].Name) {
		t.Fatalf("job name mismatch: %q", job.Name)
	}
	// Cancel finds it through the labels even though the name is truncated.
	if err := e.r.Cancel(context.Background(), owner, create); err != nil {
		t.Fatal(err)
	}
	if e.jobExists(st.JobName) {
		t.Fatal("job must be cancelled")
	}
}
