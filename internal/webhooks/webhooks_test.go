package webhooks

import (
	"context"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

func q(s string) *resource.Quantity { r := resource.MustParse(s); return &r }
func ptr[T any](v T) *T             { return &v }

func inlineJob(containers ...string) *batchv1.JobTemplateSpec {
	j := &batchv1.JobTemplateSpec{}
	for _, c := range containers {
		j.Spec.Template.Spec.Containers = append(j.Spec.Template.Spec.Containers, corev1.Container{Name: c})
	}
	return j
}

func refStep(name string) infrav1.Step {
	return infrav1.Step{Name: name, TemplateRef: &corev1.LocalObjectReference{Name: "tpl"}}
}

// errFields returns "type:field" for each error in an Invalid status error.
func errFields(t *testing.T, err error) []string {
	t.Helper()
	if err == nil {
		return nil
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("expected Invalid error, got %T: %v", err, err)
	}
	var out []string
	for _, c := range err.(apierrors.APIStatus).Status().Details.Causes {
		out = append(out, string(c.Type)+":"+c.Field)
	}
	return out
}

func checkErrs(t *testing.T, err error, want []string) {
	t.Helper()
	got := errFields(t, err)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("errors mismatch\n got: %v\nwant: %v\nerr: %v", got, want, err)
	}
}

func TestValidateSteps(t *testing.T) {
	p := field.NewPath("create")
	tests := []struct {
		name  string
		steps []infrav1.Step
		stage infrav1.StepStage
		want  []string
	}{
		{name: "valid ref and inline", stage: infrav1.CreateStage, steps: []infrav1.Step{
			refStep("a"),
			{Name: "b", Job: inlineJob("main", "side"), OutputContainer: "side", Timeout: &metav1.Duration{Duration: time.Minute}},
		}},
		{name: "duplicate names", stage: infrav1.CreateStage, steps: []infrav1.Step{refStep("a"), refStep("a")},
			want: []string{"FieldValueDuplicate:create[1].name"}},
		{name: "empty name", stage: infrav1.CreateStage, steps: []infrav1.Step{{TemplateRef: &corev1.LocalObjectReference{Name: "x"}}},
			want: []string{"FieldValueRequired:create[0].name"}},
		{name: "neither ref nor job", stage: infrav1.CreateStage, steps: []infrav1.Step{{Name: "a"}},
			want: []string{"FieldValueRequired:create[0]"}},
		{name: "both ref and job", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, Job: inlineJob("c")}},
			want: []string{"FieldValueInvalid:create[0]"}},
		{name: "empty templateRef name", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{}}},
			want: []string{"FieldValueRequired:create[0].templateRef.name"}},
		{name: "inline without containers", stage: infrav1.CreateStage, steps: []infrav1.Step{{Name: "a", Job: inlineJob()}},
			want: []string{"FieldValueRequired:create[0].job.spec.template.spec.containers"}},
		{name: "inline ttl", stage: infrav1.CreateStage, steps: func() []infrav1.Step {
			j := inlineJob("c")
			j.Spec.TTLSecondsAfterFinished = ptr(int32(10))
			return []infrav1.Step{{Name: "a", Job: j}}
		}(), want: []string{"FieldValueForbidden:create[0].job.spec.ttlSecondsAfterFinished"}},
		{name: "zero timeout", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, Timeout: &metav1.Duration{}}},
			want: []string{"FieldValueInvalid:create[0].timeout"}},
		{name: "negative timeout", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, Timeout: &metav1.Duration{Duration: -time.Second}}},
			want: []string{"FieldValueInvalid:create[0].timeout"}},
		{name: "unknown output container", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", Job: inlineJob("c"), OutputContainer: "nope"}},
			want: []string{"FieldValueInvalid:create[0].outputContainer"}},
		{name: "output container with templateRef is not checked", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, OutputContainer: "anything"}}},
		{name: "continueOnFailure on create", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, ContinueOnFailure: true}},
			want: []string{"FieldValueForbidden:create[0].continueOnFailure"}},
		{name: "continueOnFailure on delete", stage: infrav1.DeleteStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, ContinueOnFailure: true}}},
		{name: "empty param key", stage: infrav1.CreateStage, steps: []infrav1.Step{
			{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, Params: map[string]string{"": "v"}}},
			want: []string{"FieldValueInvalid:create[0].params"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := ValidateSteps(p, tt.steps, tt.stage)
			var got []string
			for _, e := range errs {
				got = append(got, string(e.Type)+":"+e.Field)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestValidateSizing(t *testing.T) {
	p := field.NewPath("resources")
	tests := []struct {
		name string
		in   *infrav1.MachineSizing
		want []string
	}{
		{name: "nil"},
		{name: "valid", in: &infrav1.MachineSizing{CPU: q("4"), Memory: q("16Gi"), Disk: q("80Gi"),
			ExtraDisks: []infrav1.DiskSpec{{Name: "etcd", Size: *q("50Gi")}}}},
		{name: "zero cpu", in: &infrav1.MachineSizing{CPU: q("0")}, want: []string{"FieldValueInvalid:resources.cpu"}},
		{name: "fractional cpu", in: &infrav1.MachineSizing{CPU: q("500m")}, want: []string{"FieldValueInvalid:resources.cpu"}},
		{name: "negative memory", in: &infrav1.MachineSizing{Memory: q("-1Gi")}, want: []string{"FieldValueInvalid:resources.memory"}},
		{name: "zero disk", in: &infrav1.MachineSizing{Disk: q("0")}, want: []string{"FieldValueInvalid:resources.disk"}},
		{name: "extra disk dup and zero", in: &infrav1.MachineSizing{ExtraDisks: []infrav1.DiskSpec{
			{Name: "a", Size: *q("1Gi")}, {Name: "a", Size: *q("0")}}},
			want: []string{"FieldValueDuplicate:resources.extraDisks[1].name", "FieldValueInvalid:resources.extraDisks[1].size"}},
		{name: "extra disk empty name", in: &infrav1.MachineSizing{ExtraDisks: []infrav1.DiskSpec{{Size: *q("1Gi")}}},
			want: []string{"FieldValueRequired:resources.extraDisks[0].name"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range ValidateSizing(p, tt.in) {
				got = append(got, string(e.Type)+":"+e.Field)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestValidateMachineSpec(t *testing.T) {
	p := field.NewPath("spec")
	tests := []struct {
		name string
		spec infrav1.JobMachineSpec
		want []string
	}{
		{name: "dynamic with flavor", spec: infrav1.JobMachineSpec{Flavor: "m"}},
		{name: "dynamic with resources", spec: infrav1.JobMachineSpec{Resources: &infrav1.MachineSizing{CPU: q("2")}}},
		{name: "pool", spec: infrav1.JobMachineSpec{HostSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}}},
		{name: "dynamic without sizing", spec: infrav1.JobMachineSpec{}, want: []string{"FieldValueRequired:spec.flavor"}},
		{name: "bad selector", spec: infrav1.JobMachineSpec{HostSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Bogus"}}}},
			want: []string{"FieldValueInvalid:spec.hostSelector"}},
		{name: "bad state", spec: infrav1.JobMachineSpec{Flavor: "m", State: &infrav1.StateSpec{Size: *q("0")}},
			want: []string{"FieldValueInvalid:spec.state.size"}},
		{name: "good state", spec: infrav1.JobMachineSpec{Flavor: "m", State: &infrav1.StateSpec{Size: *q("100Mi")}}},
		{name: "empty param key", spec: infrav1.JobMachineSpec{Flavor: "m", Params: map[string]string{"": "x"}},
			want: []string{"FieldValueInvalid:spec.params"}},
		{name: "continueOnFailure in create", spec: infrav1.JobMachineSpec{Flavor: "m",
			Create: []infrav1.Step{{Name: "a", TemplateRef: &corev1.LocalObjectReference{Name: "x"}, ContinueOnFailure: true}}},
			want: []string{"FieldValueForbidden:spec.create[0].continueOnFailure"}},
		{name: "node labels and taints", spec: infrav1.JobMachineSpec{Flavor: "m",
			NodeLabels: map[string]string{"workload": "batch", "topology.kubernetes.io/zone": "dc-a", "node.kubernetes.io/pool": "x"},
			NodeTaints: []infrav1.NodeTaint{{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoSchedule}, {Key: "dedicated", Effect: corev1.TaintEffectNoExecute}}}},
		{name: "restricted node label", spec: infrav1.JobMachineSpec{Flavor: "m",
			NodeLabels: map[string]string{"node-role.kubernetes.io/worker": ""}},
			want: []string{"FieldValueForbidden:spec.nodeLabels[node-role.kubernetes.io/worker]"}},
		{name: "bad node label value", spec: infrav1.JobMachineSpec{Flavor: "m",
			NodeLabels: map[string]string{"a": "has space"}},
			want: []string{"FieldValueInvalid:spec.nodeLabels[a]"}},
		{name: "bad and duplicate node taints", spec: infrav1.JobMachineSpec{Flavor: "m",
			NodeTaints: []infrav1.NodeTaint{
				{Key: "a", Effect: corev1.TaintEffectNoSchedule},
				{Key: "a", Effect: corev1.TaintEffectNoSchedule},
				{Key: "b", Effect: "Bogus"}}},
			want: []string{"FieldValueDuplicate:spec.nodeTaints[1]", "FieldValueNotSupported:spec.nodeTaints[2].effect"}},
		{name: "same step name in create and delete is fine", spec: infrav1.JobMachineSpec{Flavor: "m",
			Create: []infrav1.Step{refStep("a")}, Delete: []infrav1.Step{refStep("a")}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range ValidateMachineSpec(p, &tt.spec) {
				got = append(got, string(e.Type)+":"+e.Field)
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestJobMachineWebhook(t *testing.T) {
	w := &JobMachineWebhook{}
	ctx := context.Background()
	good := &infrav1.JobMachine{Spec: infrav1.JobMachineSpec{Flavor: "m", Create: []infrav1.Step{refStep("a")}}}
	if _, err := w.ValidateCreate(ctx, good); err != nil {
		t.Fatal(err)
	}
	bad := &infrav1.JobMachine{}
	bad.Name = "m1"
	_, err := w.ValidateCreate(ctx, bad)
	checkErrs(t, err, []string{"FieldValueRequired:spec.flavor"})

	// spec may change (providerID set by controller)
	updated := good.DeepCopy()
	updated.Spec.ProviderID = "job://ns/m1"
	if _, err := w.ValidateUpdate(ctx, good, updated); err != nil {
		t.Fatalf("providerID change must be allowed: %v", err)
	}
	if _, err := w.ValidateUpdate(ctx, good, bad); err == nil {
		t.Fatal("expected invalid update")
	}
	if _, err := w.ValidateDelete(ctx, good); err != nil {
		t.Fatal(err)
	}
}

func reqCtx(dryRun *bool) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{DryRun: dryRun},
	})
}

func machineTemplate(flavor string) *infrav1.JobMachineTemplate {
	t := &infrav1.JobMachineTemplate{}
	t.Name = "tpl"
	t.Spec.Template.Spec = infrav1.JobMachineSpec{Flavor: flavor, Create: []infrav1.Step{refStep("a")}}
	return t
}

func TestJobMachineTemplateWebhook(t *testing.T) {
	w := &JobMachineTemplateWebhook{}

	if _, err := w.ValidateCreate(context.Background(), machineTemplate("m")); err != nil {
		t.Fatal(err)
	}
	_, err := w.ValidateCreate(context.Background(), &infrav1.JobMachineTemplate{})
	checkErrs(t, err, []string{"FieldValueRequired:spec.template.spec.flavor"})

	withAnno := func(o *infrav1.JobMachineTemplate) *infrav1.JobMachineTemplate {
		o = o.DeepCopy()
		o.Annotations = map[string]string{clusterv1.TopologyDryRunAnnotation: ""}
		return o
	}

	tests := []struct {
		name    string
		ctx     context.Context
		oldObj  *infrav1.JobMachineTemplate
		newObj  *infrav1.JobMachineTemplate
		wantErr []string
		badReq  bool
	}{
		{name: "unchanged spec", ctx: reqCtx(nil), oldObj: machineTemplate("m"), newObj: machineTemplate("m")},
		{name: "changed spec rejected", ctx: reqCtx(nil), oldObj: machineTemplate("m"), newObj: machineTemplate("l"),
			wantErr: []string{"FieldValueForbidden:spec.template.spec"}},
		{name: "changed spec rejected, dry-run without annotation", ctx: reqCtx(ptr(true)), oldObj: machineTemplate("m"), newObj: machineTemplate("l"),
			wantErr: []string{"FieldValueForbidden:spec.template.spec"}},
		{name: "changed spec rejected, annotation without dry-run", ctx: reqCtx(nil), oldObj: machineTemplate("m"), newObj: withAnno(machineTemplate("l")),
			wantErr: []string{"FieldValueForbidden:spec.template.spec"}},
		{name: "changed spec rejected, dryRun=false with annotation", ctx: reqCtx(ptr(false)), oldObj: machineTemplate("m"), newObj: withAnno(machineTemplate("l")),
			wantErr: []string{"FieldValueForbidden:spec.template.spec"}},
		{name: "topology dry-run bypasses immutability", ctx: reqCtx(ptr(true)), oldObj: machineTemplate("m"), newObj: withAnno(machineTemplate("l"))},
		{name: "dry-run still validates spec", ctx: reqCtx(ptr(true)), oldObj: machineTemplate("m"), newObj: withAnno(machineTemplate("")),
			wantErr: []string{"FieldValueRequired:spec.template.spec.flavor"}},
		{name: "metadata and status changes allowed", ctx: reqCtx(nil), oldObj: machineTemplate("m"), newObj: func() *infrav1.JobMachineTemplate {
			n := machineTemplate("m")
			n.Labels = map[string]string{"x": "y"}
			n.Status.Capacity = corev1.ResourceList{corev1.ResourceCPU: *q("4")}
			return n
		}()},
		{name: "semantically equal quantities", ctx: reqCtx(nil),
			oldObj: func() *infrav1.JobMachineTemplate {
				o := machineTemplate("m")
				o.Spec.Template.Spec.Resources = &infrav1.MachineSizing{Memory: q("1Gi")}
				return o
			}(),
			newObj: func() *infrav1.JobMachineTemplate {
				n := machineTemplate("m")
				n.Spec.Template.Spec.Resources = &infrav1.MachineSizing{Memory: q("1024Mi")}
				return n
			}()},
		{name: "missing admission request", ctx: context.Background(), oldObj: machineTemplate("m"), newObj: machineTemplate("m"), badReq: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := w.ValidateUpdate(tt.ctx, tt.oldObj, tt.newObj)
			if tt.badReq {
				if !apierrors.IsBadRequest(err) {
					t.Fatalf("expected BadRequest, got %v", err)
				}
				return
			}
			checkErrs(t, err, tt.wantErr)
		})
	}
}

func TestJobClusterWebhook(t *testing.T) {
	w := &JobClusterWebhook{}
	ctx := context.Background()
	tests := []struct {
		name string
		spec infrav1.JobClusterSpec
		want []string
	}{
		{name: "empty", spec: infrav1.JobClusterSpec{}},
		{name: "valid", spec: infrav1.JobClusterSpec{
			ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "10.0.0.1", Port: 6443},
			FailureDomains:       []clusterv1.FailureDomain{{Name: "a"}, {Name: "b"}},
			State:                &infrav1.StateSpec{Size: *q("1Mi")},
			Create:               []infrav1.Step{refStep("reserve")},
		}},
		{name: "host without port", spec: infrav1.JobClusterSpec{ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "h"}},
			want: []string{"FieldValueInvalid:spec.controlPlaneEndpoint.port"}},
		{name: "port too high", spec: infrav1.JobClusterSpec{ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "h", Port: 70000}},
			want: []string{"FieldValueInvalid:spec.controlPlaneEndpoint.port"}},
		{name: "port without host", spec: infrav1.JobClusterSpec{ControlPlaneEndpoint: clusterv1.APIEndpoint{Port: 6443}},
			want: []string{"FieldValueRequired:spec.controlPlaneEndpoint.host"}},
		{name: "dup failure domains", spec: infrav1.JobClusterSpec{FailureDomains: []clusterv1.FailureDomain{{Name: "a"}, {Name: "a"}}},
			want: []string{"FieldValueDuplicate:spec.failureDomains[1].name"}},
		{name: "empty failure domain", spec: infrav1.JobClusterSpec{FailureDomains: []clusterv1.FailureDomain{{}}},
			want: []string{"FieldValueRequired:spec.failureDomains[0].name"}},
		{name: "bad state", spec: infrav1.JobClusterSpec{State: &infrav1.StateSpec{Size: *q("0")}},
			want: []string{"FieldValueInvalid:spec.state.size"}},
		{name: "bad steps", spec: infrav1.JobClusterSpec{Create: []infrav1.Step{refStep("a"), refStep("a")}},
			want: []string{"FieldValueDuplicate:spec.create[1].name"}},
		{name: "empty param key", spec: infrav1.JobClusterSpec{Params: map[string]string{"": ""}},
			want: []string{"FieldValueInvalid:spec.params"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &infrav1.JobCluster{Spec: tt.spec}
			_, err := w.ValidateCreate(ctx, c)
			checkErrs(t, err, tt.want)
			_, err = w.ValidateUpdate(ctx, &infrav1.JobCluster{}, c)
			checkErrs(t, err, tt.want)
		})
	}
	if _, err := w.ValidateDelete(ctx, &infrav1.JobCluster{}); err != nil {
		t.Fatal(err)
	}
}

func TestJobClusterTemplateWebhook(t *testing.T) {
	w := &JobClusterTemplateWebhook{}
	mk := func(host string, anno bool) *infrav1.JobClusterTemplate {
		o := &infrav1.JobClusterTemplate{}
		o.Spec.Template.Spec.ControlPlaneEndpoint = clusterv1.APIEndpoint{Host: host, Port: 6443}
		if anno {
			o.Annotations = map[string]string{clusterv1.TopologyDryRunAnnotation: ""}
		}
		return o
	}
	if _, err := w.ValidateCreate(context.Background(), mk("a", false)); err != nil {
		t.Fatal(err)
	}
	_, err := w.ValidateCreate(context.Background(), mk("a", false))
	checkErrs(t, err, nil)

	_, err = w.ValidateUpdate(reqCtx(nil), mk("a", false), mk("a", false))
	checkErrs(t, err, nil)
	_, err = w.ValidateUpdate(reqCtx(nil), mk("a", false), mk("b", false))
	checkErrs(t, err, []string{"FieldValueForbidden:spec.template.spec"})
	_, err = w.ValidateUpdate(reqCtx(ptr(true)), mk("a", false), mk("b", true))
	checkErrs(t, err, nil)
	_, err = w.ValidateUpdate(reqCtx(ptr(true)), mk("a", false), mk("b", false))
	checkErrs(t, err, []string{"FieldValueForbidden:spec.template.spec"})
	_, err = w.ValidateUpdate(context.Background(), mk("a", false), mk("a", false))
	if !apierrors.IsBadRequest(err) {
		t.Fatalf("expected BadRequest, got %v", err)
	}
}

func jobTemplate(image string) *infrav1.JobTemplate {
	t := &infrav1.JobTemplate{}
	t.Name = "jt"
	t.Spec.Template = *inlineJob("main")
	t.Spec.Template.Spec.Template.Spec.Containers[0].Image = image
	return t
}

func TestJobTemplateWebhook(t *testing.T) {
	w := &JobTemplateWebhook{}
	ctx := context.Background()

	if _, err := w.ValidateCreate(ctx, jobTemplate("a")); err != nil {
		t.Fatal(err)
	}
	_, err := w.ValidateCreate(ctx, &infrav1.JobTemplate{})
	checkErrs(t, err, []string{"FieldValueRequired:spec.template.spec.template.spec.containers"})

	ttl := jobTemplate("a")
	ttl.Spec.Template.Spec.TTLSecondsAfterFinished = ptr(int32(5))
	ttl.Spec.DefaultParams = map[string]string{"": "x"}
	_, err = w.ValidateCreate(ctx, ttl)
	checkErrs(t, err, []string{"FieldValueInvalid:spec.defaultParams", "FieldValueForbidden:spec.template.spec.ttlSecondsAfterFinished"})

	_, err = w.ValidateUpdate(ctx, jobTemplate("a"), jobTemplate("a"))
	checkErrs(t, err, nil)
	_, err = w.ValidateUpdate(ctx, jobTemplate("a"), jobTemplate("b"))
	checkErrs(t, err, []string{"FieldValueForbidden:spec"})

	// metadata changes are allowed
	n := jobTemplate("a")
	n.Labels = map[string]string{"x": "y"}
	n.Annotations = map[string]string{"x": "y"}
	_, err = w.ValidateUpdate(ctx, jobTemplate("a"), n)
	checkErrs(t, err, nil)
	if _, err := w.ValidateDelete(ctx, n); err != nil {
		t.Fatal(err)
	}
}

func TestJobHostWebhook(t *testing.T) {
	w := &JobHostWebhook{}
	ctx := context.Background()
	tests := []struct {
		name string
		spec infrav1.JobHostSpec
		want []string
	}{
		{name: "empty", spec: infrav1.JobHostSpec{}},
		{name: "valid", spec: infrav1.JobHostSpec{
			Addresses: []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.21"}},
			Capacity:  &infrav1.HostCapacity{CPU: q("8"), Memory: q("32Gi"), Disk: q("200Gi")},
			Vars:      map[string]string{"sshUser": "ubuntu"},
		}},
		{name: "empty address", spec: infrav1.JobHostSpec{Addresses: []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP}}},
			want: []string{"FieldValueRequired:spec.addresses[0].address"}},
		{name: "non-positive capacity", spec: infrav1.JobHostSpec{Capacity: &infrav1.HostCapacity{CPU: q("0"), Memory: q("-1"), Disk: q("0")}},
			want: []string{"FieldValueInvalid:spec.capacity.cpu", "FieldValueInvalid:spec.capacity.memory", "FieldValueInvalid:spec.capacity.disk"}},
		{name: "empty var key", spec: infrav1.JobHostSpec{Vars: map[string]string{"": "x"}},
			want: []string{"FieldValueInvalid:spec.vars"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &infrav1.JobHost{Spec: tt.spec}
			_, err := w.ValidateCreate(ctx, h)
			checkErrs(t, err, tt.want)
			_, err = w.ValidateUpdate(ctx, &infrav1.JobHost{}, h)
			checkErrs(t, err, tt.want)
		})
	}
	if _, err := w.ValidateDelete(ctx, &infrav1.JobHost{}); err != nil {
		t.Fatal(err)
	}
}
