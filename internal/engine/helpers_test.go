package engine

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

const testNS = "ns"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newMachine(name string) *v1alpha1.JobMachine {
	return &v1alpha1.JobMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, UID: types.UID("uid-" + name)}}
}

func newCluster(name string) *v1alpha1.JobCluster {
	return &v1alpha1.JobCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, UID: types.UID("uid-" + name)}}
}

func newFake(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithStatusSubresource(&batchv1.Job{}).Build()
}

type env struct {
	t      *testing.T
	c      client.Client
	r      *Runner
	scheme *runtime.Scheme
	owner  client.Object
}

func newEnv(t *testing.T, owner client.Object, objs ...client.Object) *env {
	t.Helper()
	c := newFake(t, objs...)
	return &env{t: t, c: c, r: &Runner{Client: c}, scheme: testScheme(t), owner: owner}
}

func inlineStep(name string, containers ...string) v1alpha1.Step {
	if len(containers) == 0 {
		containers = []string{"main"}
	}
	var cs []corev1.Container
	for _, n := range containers {
		cs = append(cs, corev1.Container{Name: n, Image: "busybox"})
	}
	return v1alpha1.Step{
		Name: name,
		Job: &batchv1.JobTemplateSpec{
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: cs}}},
		},
	}
}

func (e *env) request(stage v1alpha1.StepStage, steps []v1alpha1.Step, statuses []v1alpha1.StepStatus, outputs map[string]map[string]string) Request {
	return Request{
		Owner:    e.owner,
		Scheme:   e.scheme,
		Stage:    stage,
		Steps:    steps,
		Statuses: statuses,
		Outputs:  outputs,
		Identity: Identity{ClusterName: "c1", MachineName: e.owner.GetName(), Namespace: testNS},
	}
}

func (e *env) reconcile(req Request) Result {
	e.t.Helper()
	res, err := e.r.Reconcile(context.Background(), req)
	if err != nil {
		e.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (e *env) getJob(name string) *batchv1.Job {
	e.t.Helper()
	var j batchv1.Job
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, &j); err != nil {
		e.t.Fatalf("get job %s: %v", name, err)
	}
	return &j
}

func (e *env) jobExists(name string) bool {
	e.t.Helper()
	var j batchv1.Job
	err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, &j)
	return err == nil
}

func (e *env) setJobCondition(name string, t batchv1.JobConditionType, reason, msg string) {
	e.t.Helper()
	j := e.getJob(name)
	j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{
		Type: t, Status: corev1.ConditionTrue, Reason: reason, Message: msg,
	})
	if err := e.c.Status().Update(context.Background(), j); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) complete(job string) { e.t.Helper(); e.setJobCondition(job, batchv1.JobComplete, "", "") }
func (e *env) fail(job string) {
	e.t.Helper()
	e.setJobCondition(job, batchv1.JobFailed, "BackoffLimitExceeded", "Job has reached the specified backoff limit")
}
func (e *env) failDeadline(job string) {
	e.t.Helper()
	e.setJobCondition(job, batchv1.JobFailed, "DeadlineExceeded", "Job was active longer than specified deadline")
}

// addPod creates a pod of the Job with a terminated container carrying message.
func (e *env) addPod(job, podName, container, message string, phase corev1.PodPhase, age time.Duration) {
	e.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              podName,
			Namespace:         testNS,
			Labels:            map[string]string{"job-name": job},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
		},
		Status: corev1.PodStatus{
			Phase: phase,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  container,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}},
			}},
		},
	}
	if err := e.c.Create(context.Background(), pod); err != nil {
		e.t.Fatal(err)
	}
}

func findStatus(t *testing.T, statuses []v1alpha1.StepStatus, stage v1alpha1.StepStage, name string) v1alpha1.StepStatus {
	t.Helper()
	for _, s := range statuses {
		if s.Stage == stage && s.Name == name {
			return s
		}
	}
	t.Fatalf("no status for %s/%s in %+v", stage, name, statuses)
	return v1alpha1.StepStatus{}
}

func envMap(vars []corev1.EnvVar) map[string]string {
	m := map[string]string{}
	for _, v := range vars {
		m[v.Name] = v.Value
	}
	return m
}
