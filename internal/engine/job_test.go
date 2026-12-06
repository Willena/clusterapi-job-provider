package engine

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func TestJobName(t *testing.T) {
	if got := JobName("m-1", v1alpha1.CreateStage, "order-vm"); got != "m-1-create-order-vm" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("a", 60)
	n1 := JobName(long, v1alpha1.CreateStage, "step-one")
	n2 := JobName(long, v1alpha1.CreateStage, "step-two")
	n1again := JobName(long, v1alpha1.CreateStage, "step-one")
	if n1 != n1again {
		t.Fatalf("not deterministic: %q vs %q", n1, n1again)
	}
	if n1 == n2 {
		t.Fatalf("different steps must give different names: %q", n1)
	}
	for _, n := range []string{n1, n2} {
		if len(n) > 63 {
			t.Fatalf("name too long (%d): %q", len(n), n)
		}
		if errs := validation.IsDNS1123Label(n); len(errs) > 0 {
			t.Fatalf("%q is not a DNS label: %v", n, errs)
		}
	}
	// A truncation that lands on a '-' must not leave "--".
	tricky := JobName(strings.Repeat("a", 53)+"-", v1alpha1.DeleteStage, "x")
	if errs := validation.IsDNS1123Label(tricky); len(errs) > 0 {
		t.Fatalf("%q is not a DNS label: %v", tricky, errs)
	}
	dotted := JobName("host.example.com", v1alpha1.DeleteStage, "x")
	if errs := validation.IsDNS1123Label(dotted); len(errs) > 0 {
		t.Fatalf("%q is not a DNS label: %v", dotted, errs)
	}
}

func TestEnvVarName(t *testing.T) {
	cases := map[string]string{
		"cloudboltGroup": "P_CLOUDBOLTGROUP",
		"my-key.v2":      "P_MY_KEY_V2",
		"a b/c":          "P_A_B_C",
		"ok_1":           "P_OK_1",
	}
	for in, want := range cases {
		if got := EnvVarName("P_", in); got != want {
			t.Errorf("EnvVarName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildJobBasics(t *testing.T) {
	owner := newMachine("m-1")
	e := newEnv(t, owner)
	step := inlineStep("order-vm", "main", "sidecar")
	step.Job.Labels = map[string]string{"from": "template"}
	step.Job.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
	step.Job.Spec.TTLSecondsAfterFinished = ptr.To(int32(10))
	step.Job.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox"}}
	step.Timeout = &metav1.Duration{Duration: 45 * time.Minute}

	job, err := e.r.BuildJob(context.Background(), e.request(v1alpha1.CreateStage, []v1alpha1.Step{step}, nil, nil), step)
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != "m-1-create-order-vm" || job.Namespace != testNS {
		t.Fatalf("name/namespace: %s/%s", job.Namespace, job.Name)
	}
	wantLabels := map[string]string{
		"from":                    "template",
		v1alpha1.MachineNameLabel: "m-1",
		v1alpha1.StageLabel:       "create",
		v1alpha1.StepLabel:        "order-vm",
	}
	if !reflect.DeepEqual(job.Labels, wantLabels) {
		t.Fatalf("job labels = %v", job.Labels)
	}
	podLabels := job.Spec.Template.Labels
	for _, k := range []string{v1alpha1.MachineNameLabel, v1alpha1.StageLabel, v1alpha1.StepLabel} {
		if podLabels[k] != wantLabels[k] {
			t.Fatalf("pod label %s = %q", k, podLabels[k])
		}
	}
	ref := metav1.GetControllerOf(job)
	if ref == nil || ref.Name != "m-1" || ref.Kind != "JobMachine" || ref.UID != owner.UID {
		t.Fatalf("controller ref = %+v", ref)
	}
	if job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("restartPolicy = %s", job.Spec.Template.Spec.RestartPolicy)
	}
	if job.Spec.TTLSecondsAfterFinished != nil {
		t.Fatal("ttlSecondsAfterFinished must be cleared")
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 2 {
		t.Fatalf("backoffLimit = %v", job.Spec.BackoffLimit)
	}
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 2700 {
		t.Fatalf("activeDeadlineSeconds = %v", job.Spec.ActiveDeadlineSeconds)
	}
	pod := job.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("service account token must not be automounted")
	}
	for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
		if c.TerminationMessagePath != "/dev/termination-log" {
			t.Fatalf("container %s terminationMessagePath = %q", c.Name, c.TerminationMessagePath)
		}
	}
	// The input step must not be modified.
	if step.Job.Spec.TTLSecondsAfterFinished == nil || step.Job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Fatal("BuildJob mutated the step")
	}
	if len(step.Job.Spec.Template.Spec.Containers[0].Env) != 0 {
		t.Fatal("BuildJob mutated the step containers")
	}
}

func TestBuildJobKeepsExplicitSettings(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("s")
	step.Job.Spec.BackoffLimit = ptr.To(int32(0))
	step.Job.Spec.ActiveDeadlineSeconds = ptr.To(int64(99))
	step.Job.Spec.Template.Spec.ServiceAccountName = "runner"
	job, err := e.r.BuildJob(context.Background(), e.request(v1alpha1.CreateStage, nil, nil, nil), step)
	if err != nil {
		t.Fatal(err)
	}
	if *job.Spec.BackoffLimit != 0 {
		t.Fatalf("backoffLimit = %d", *job.Spec.BackoffLimit)
	}
	if *job.Spec.ActiveDeadlineSeconds != 99 {
		t.Fatalf("activeDeadlineSeconds = %d", *job.Spec.ActiveDeadlineSeconds)
	}
	if job.Spec.Template.Spec.AutomountServiceAccountToken != nil {
		t.Fatal("automount must be left alone when a service account is set")
	}

	step = inlineStep("s")
	step.Job.Spec.Template.Spec.AutomountServiceAccountToken = ptr.To(true)
	job, err = e.r.BuildJob(context.Background(), e.request(v1alpha1.CreateStage, nil, nil, nil), step)
	if err != nil {
		t.Fatal(err)
	}
	if !*job.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatal("explicit automount must be kept")
	}
}

func TestBuildJobClusterOwnerLabels(t *testing.T) {
	owner := newCluster("c-1")
	e := newEnv(t, owner)
	step := inlineStep("reserve-vip")
	job, err := e.r.BuildJob(context.Background(), e.request(v1alpha1.CreateStage, nil, nil, nil), step)
	if err != nil {
		t.Fatal(err)
	}
	if job.Labels[v1alpha1.ClusterObjectNameLabel] != "c-1" {
		t.Fatalf("labels = %v", job.Labels)
	}
	if _, ok := job.Labels[v1alpha1.MachineNameLabel]; ok {
		t.Fatal("JobCluster Jobs must not carry the machine label")
	}
	if ref := metav1.GetControllerOf(job); ref == nil || ref.Kind != "JobCluster" {
		t.Fatalf("controller ref = %+v", ref)
	}
}

func TestBuildJobLongOwnerName(t *testing.T) {
	owner := newMachine(strings.Repeat("m", 70))
	e := newEnv(t, owner)
	job, err := e.r.BuildJob(context.Background(), e.request(v1alpha1.DeleteStage, nil, nil, nil), inlineStep("decommission"))
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Name) > 63 || len(validation.IsDNS1123Label(job.Name)) > 0 {
		t.Fatalf("bad job name %q", job.Name)
	}
	for k, v := range job.Labels {
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			t.Fatalf("label %s=%q invalid: %v", k, v, errs)
		}
	}
}

func TestBuildJobTemplateRefAndParamPrecedence(t *testing.T) {
	jt := &v1alpha1.JobTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "recipe", Namespace: testNS},
		Spec: v1alpha1.JobTemplateSpec{
			DefaultParams: map[string]string{"a": "template", "b": "template", "c": "template", "only-template": "t"},
			Template: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "recipe:1"}},
			}}}},
		},
	}
	e := newEnv(t, newMachine("m-1"), jt)
	step := v1alpha1.Step{Name: "s", TemplateRef: &corev1.LocalObjectReference{Name: "recipe"}, Params: map[string]string{"c": "step"}}
	req := e.request(v1alpha1.CreateStage, []v1alpha1.Step{step}, nil, nil)
	req.OwnerParams = map[string]string{"b": "owner", "c": "owner", "only-owner": "o"}
	job, err := e.r.BuildJob(context.Background(), req, step)
	if err != nil {
		t.Fatal(err)
	}
	if job.Spec.Template.Spec.Containers[0].Image != "recipe:1" {
		t.Fatal("template not used")
	}
	env := envMap(job.Spec.Template.Spec.Containers[0].Env)
	want := map[string]string{
		"CAPI_PARAM_A":             "template",
		"CAPI_PARAM_B":             "owner",
		"CAPI_PARAM_C":             "step",
		"CAPI_PARAM_ONLY_TEMPLATE": "t",
		"CAPI_PARAM_ONLY_OWNER":    "o",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}

	// The JobTemplate stored in the API is not modified by BuildJob.
	var stored v1alpha1.JobTemplate
	if err := e.c.Get(context.Background(), client.ObjectKeyFromObject(jt), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Spec.Template.Spec.Template.Spec.Containers[0].Env) != 0 {
		t.Fatal("template modified")
	}
}

func TestBuildJobInvalidSteps(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	req := e.request(v1alpha1.CreateStage, nil, nil, nil)

	_, err := e.r.BuildJob(context.Background(), req, v1alpha1.Step{Name: "s", TemplateRef: &corev1.LocalObjectReference{Name: "nope"}})
	var sf *stepFailure
	if err == nil || !asStepFailure(err, &sf) || !strings.Contains(sf.msg, `"nope"`) {
		t.Fatalf("missing template: %v", err)
	}
	if _, err := e.r.BuildJob(context.Background(), req, v1alpha1.Step{Name: "s"}); err == nil {
		t.Fatal("expected an error for a step without job")
	}
	empty := v1alpha1.Step{Name: "s", Job: &batchv1.JobTemplateSpec{}}
	if _, err := e.r.BuildJob(context.Background(), req, empty); err == nil {
		t.Fatal("expected an error for a job without container")
	}
}

func asStepFailure(err error, target **stepFailure) bool {
	sf, ok := err.(*stepFailure)
	if ok {
		*target = sf
	}
	return ok
}

func TestEnvIdentitySizingAndUnits(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("s", "main", "second")
	step.Job.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox"}}
	req := e.request(v1alpha1.CreateStage, []v1alpha1.Step{step}, nil, nil)
	req.Identity = Identity{
		ClusterName: "c1", MachineName: "m-1", Namespace: testNS, MachineUID: "uid-1",
		Role: "control-plane", ProviderID: "job://ns/m-1", FailureDomain: "dc-a",
	}
	req.Sizing = Sizing{
		Flavor: "medium",
		Resources: &v1alpha1.MachineSizing{
			CPU:    q("4"),
			Memory: q("1537Ki"), // rounds up to 2 MiB
			Disk:   q("80Gi"),
			ExtraDisks: []v1alpha1.DiskSpec{
				{Name: "etcd", Size: *q("50Gi")},
				{Name: "data", Size: *q("1500Mi"), Params: map[string]string{"tier": "ssd"}}, // rounds up to 2 GiB
			},
		},
	}
	job, err := e.r.BuildJob(context.Background(), req, step)
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	all := append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...)
	if len(all) != 3 {
		t.Fatalf("containers = %d", len(all))
	}
	for _, c := range all {
		env := envMap(c.Env)
		want := map[string]string{
			"CAPI_CLUSTER_NAME":         "c1",
			"CAPI_MACHINE_NAME":         "m-1",
			"CAPI_NAMESPACE":            testNS,
			"CAPI_MACHINE_UID":          "uid-1",
			"CAPI_ROLE":                 "control-plane",
			"CAPI_PROVIDER_ID":          "job://ns/m-1",
			"CAPI_FAILURE_DOMAIN":       "dc-a",
			"CAPI_FLAVOR":               "medium",
			"CAPI_RESOURCES_CPU":        "4",
			"CAPI_RESOURCES_MEMORY_MIB": "2",
			"CAPI_RESOURCES_DISK_GIB":   "80",
		}
		for k, v := range want {
			if env[k] != v {
				t.Errorf("container %s: %s = %q, want %q", c.Name, k, env[k], v)
			}
		}
		var disks []struct {
			Name    string            `json:"name"`
			SizeGiB int64             `json:"sizeGiB"`
			Params  map[string]string `json:"params"`
		}
		if err := json.Unmarshal([]byte(env["CAPI_RESOURCES_EXTRA_DISKS"]), &disks); err != nil {
			t.Fatalf("extra disks: %v (%q)", err, env["CAPI_RESOURCES_EXTRA_DISKS"])
		}
		if len(disks) != 2 || disks[0].Name != "etcd" || disks[0].SizeGiB != 50 || disks[0].Params == nil || len(disks[0].Params) != 0 ||
			disks[1].SizeGiB != 2 || disks[1].Params["tier"] != "ssd" {
			t.Fatalf("extra disks = %+v", disks)
		}
		if !strings.Contains(env["CAPI_RESOURCES_EXTRA_DISKS"], `"params":{}`) {
			t.Fatalf("extra disks should carry empty params: %s", env["CAPI_RESOURCES_EXTRA_DISKS"])
		}
		for _, k := range []string{"CAPI_HOST_NAME", "CAPI_HOST_ADDRESS", "CAPI_HOST_ADDRESSES"} {
			if _, ok := env[k]; ok {
				t.Errorf("%s must not be set without a host", k)
			}
		}
	}
}

func TestEnvOnlySpecifiedSizingAndNonEmptyIdentity(t *testing.T) {
	e := newEnv(t, newCluster("c-1"))
	step := inlineStep("s")
	req := e.request(v1alpha1.CreateStage, nil, nil, nil)
	req.Identity = Identity{ClusterName: "c1", Namespace: testNS}
	req.Sizing = Sizing{Resources: &v1alpha1.MachineSizing{Disk: q("10Gi")}}
	job, err := e.r.BuildJob(context.Background(), req, step)
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(job.Spec.Template.Spec.Containers[0].Env)
	for _, k := range []string{"CAPI_MACHINE_NAME", "CAPI_MACHINE_UID", "CAPI_ROLE", "CAPI_PROVIDER_ID", "CAPI_FAILURE_DOMAIN",
		"CAPI_FLAVOR", "CAPI_RESOURCES_CPU", "CAPI_RESOURCES_MEMORY_MIB", "CAPI_RESOURCES_EXTRA_DISKS"} {
		if v, ok := env[k]; ok {
			t.Errorf("%s = %q must not be set", k, v)
		}
	}
	if env["CAPI_RESOURCES_DISK_GIB"] != "10" || env["CAPI_CLUSTER_NAME"] != "c1" {
		t.Fatalf("env = %v", env)
	}
}

func TestEnvNodeLabelsAndTaints(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	req := e.request(v1alpha1.CreateStage, nil, nil, nil)
	req.NodeLabels = map[string]string{"workload": "batch", "app.example.com/tier": "gold"}
	req.NodeTaints = []v1alpha1.NodeTaint{
		{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoSchedule},
		{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoExecute},
		{Key: "alpha", Effect: corev1.TaintEffectPreferNoSchedule},
	}
	job, err := e.r.BuildJob(context.Background(), req, inlineStep("s"))
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(job.Spec.Template.Spec.Containers[0].Env)
	if got, want := env["CAPI_NODE_LABELS"], "app.example.com/tier=gold,workload=batch"; got != want {
		t.Errorf("CAPI_NODE_LABELS = %q, want %q", got, want)
	}
	if got, want := env["CAPI_NODE_TAINTS"], "alpha=:PreferNoSchedule,dedicated=batch:NoExecute,dedicated=batch:NoSchedule"; got != want {
		t.Errorf("CAPI_NODE_TAINTS = %q, want %q", got, want)
	}

	req.NodeLabels, req.NodeTaints = nil, nil
	job, err = e.r.BuildJob(context.Background(), req, inlineStep("s"))
	if err != nil {
		t.Fatal(err)
	}
	env = envMap(job.Spec.Template.Spec.Containers[0].Env)
	for _, k := range []string{"CAPI_NODE_LABELS", "CAPI_NODE_TAINTS"} {
		if v, ok := env[k]; ok {
			t.Errorf("%s = %q must not be set", k, v)
		}
	}
}

func TestEnvOrderUserEntriesAfterOurs(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("s")
	step.Job.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{
		{Name: "MY_NAME", Value: "vm-$(CAPI_MACHINE_NAME)"},
		{Name: "CAPI_ROLE", Value: "overridden"},
	}
	job, err := e.r.BuildJob(context.Background(), e.request(v1alpha1.CreateStage, nil, nil, nil), step)
	if err != nil {
		t.Fatal(err)
	}
	vars := job.Spec.Template.Spec.Containers[0].Env
	idx := map[string]int{}
	for i, v := range vars {
		idx[v.Name] = i
	}
	if idx["CAPI_MACHINE_NAME"] >= idx["MY_NAME"] {
		t.Fatalf("engine vars must come first: %v", vars)
	}
	last := vars[len(vars)-1]
	if last.Name != "CAPI_ROLE" || last.Value != "overridden" {
		t.Fatalf("user entries must come last: %v", vars)
	}
}

func TestEnvValuesAreEscapedForKubernetesExpansion(t *testing.T) {
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("s")
	step.Params = map[string]string{"pw": "p$(CAPI_MACHINE_NAME)"}
	job, err := e.r.BuildJob(context.Background(), e.request(v1alpha1.CreateStage, nil, nil, nil), step)
	if err != nil {
		t.Fatal(err)
	}
	if got := envMap(job.Spec.Template.Spec.Containers[0].Env)["CAPI_PARAM_PW"]; got != "p$$(CAPI_MACHINE_NAME)" {
		t.Fatalf("CAPI_PARAM_PW = %q", got)
	}
}

func TestEnvOutputsAndHost(t *testing.T) {
	host := &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: "host21", Namespace: testNS},
		Spec: v1alpha1.JobHostSpec{
			Addresses: []clusterv1.MachineAddress{
				{Type: clusterv1.MachineExternalIP, Address: "1.2.3.4"},
				{Type: clusterv1.MachineInternalIP, Address: "10.0.0.21"},
			},
			Vars:           map[string]string{"sshUser": "ubuntu", "ssh-port": "22"},
			CredentialsRef: &corev1.LocalObjectReference{Name: "host21-ssh"},
		},
	}
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("configure")
	req := e.request(v1alpha1.CreateStage, nil, nil, map[string]map[string]string{
		"order-vm": {"vmId": "1234", "order.id": "99"},
	})
	req.Host = host
	job, err := e.r.BuildJob(context.Background(), req, step)
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(job.Spec.Template.Spec.Containers[0].Env)
	want := map[string]string{
		"CAPI_OUTPUT_ORDER_VM_VMID":     "1234",
		"CAPI_OUTPUT_ORDER_VM_ORDER_ID": "99",
		"CAPI_HOST_NAME":                "host21",
		"CAPI_HOST_ADDRESS":             "10.0.0.21",
		"CAPI_HOST_VAR_SSHUSER":         "ubuntu",
		"CAPI_HOST_VAR_SSH_PORT":        "22",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	var addrs []map[string]string
	if err := json.Unmarshal([]byte(env["CAPI_HOST_ADDRESSES"]), &addrs); err != nil || len(addrs) != 2 ||
		addrs[0]["type"] != "ExternalIP" || addrs[1]["address"] != "10.0.0.21" {
		t.Fatalf("CAPI_HOST_ADDRESSES = %q (%v)", env["CAPI_HOST_ADDRESSES"], err)
	}

	// Without an InternalIP the first address is used.
	host.Spec.Addresses = []clusterv1.MachineAddress{{Type: clusterv1.MachineExternalIP, Address: "1.2.3.4"}}
	job, err = e.r.BuildJob(context.Background(), req, step)
	if err != nil {
		t.Fatal(err)
	}
	if got := envMap(job.Spec.Template.Spec.Containers[0].Env)["CAPI_HOST_ADDRESS"]; got != "1.2.3.4" {
		t.Fatalf("CAPI_HOST_ADDRESS = %q", got)
	}
}

func TestVolumesAndMounts(t *testing.T) {
	host := &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: "host21", Namespace: testNS},
		Spec:       v1alpha1.JobHostSpec{CredentialsRef: &corev1.LocalObjectReference{Name: "host21-ssh"}},
	}
	e := newEnv(t, newMachine("m-1"))
	step := inlineStep("s", "main", "second")
	step.Job.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "busybox"}}
	step.Job.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	step.Job.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}

	req := e.request(v1alpha1.CreateStage, nil, nil, nil)
	req.Host = host
	req.BootstrapSecretName = "m-1-bootstrap"
	req.StatePVCName = "m-1-state"
	job, err := e.r.BuildJob(context.Background(), req, step)
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		vols[v.Name] = v
	}
	if len(vols) != 4 || vols["scratch"].EmptyDir == nil {
		t.Fatalf("volumes = %+v", pod.Volumes)
	}
	if vols["capi-bootstrap"].Secret == nil || vols["capi-bootstrap"].Secret.SecretName != "m-1-bootstrap" {
		t.Fatalf("bootstrap volume = %+v", vols["capi-bootstrap"])
	}
	if vols["capi-host-credentials"].Secret == nil || vols["capi-host-credentials"].Secret.SecretName != "host21-ssh" {
		t.Fatalf("host credentials volume = %+v", vols["capi-host-credentials"])
	}
	if vols["capi-state"].PersistentVolumeClaim == nil || vols["capi-state"].PersistentVolumeClaim.ClaimName != "m-1-state" {
		t.Fatalf("state volume = %+v", vols["capi-state"])
	}
	wantMounts := map[string]struct {
		path     string
		readOnly bool
	}{
		"capi-bootstrap":        {"/run/capi/bootstrap", true},
		"capi-host-credentials": {"/run/capi/host-credentials", true},
		"capi-state":            {"/run/capi/state", false},
	}
	for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
		got := map[string]corev1.VolumeMount{}
		for _, m := range c.VolumeMounts {
			got[m.Name] = m
		}
		for name, w := range wantMounts {
			m, ok := got[name]
			if !ok || m.MountPath != w.path || m.ReadOnly != w.readOnly {
				t.Errorf("container %s: mount %s = %+v, want %+v", c.Name, name, m, w)
			}
		}
	}
	if len(pod.Containers[0].VolumeMounts) != 4 {
		t.Fatalf("the template mount must be kept: %+v", pod.Containers[0].VolumeMounts)
	}

	// Without secrets and state nothing is mounted.
	req.Host, req.BootstrapSecretName, req.StatePVCName = nil, "", ""
	job, err = e.r.BuildJob(context.Background(), req, inlineStep("s"))
	if err != nil {
		t.Fatal(err)
	}
	if len(job.Spec.Template.Spec.Volumes) != 0 || len(job.Spec.Template.Spec.Containers[0].VolumeMounts) != 0 {
		t.Fatalf("unexpected volumes: %+v", job.Spec.Template.Spec)
	}
}
