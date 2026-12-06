package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

func reconcileTemplate(t *testing.T, tpl *v1alpha1.JobMachineTemplate) *v1alpha1.JobMachineTemplate {
	t.Helper()
	c := ctClient(t, tpl)
	r := &JobMachineTemplateReconciler{Client: c, Scheme: c.Scheme()}
	for range 2 { // the second pass must be a no-op
		if _, err := r.Reconcile(context.Background(), ctRequest(tpl.Name)); err != nil {
			t.Fatal(err)
		}
	}
	out := &v1alpha1.JobMachineTemplate{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(tpl), out); err != nil {
		t.Fatal(err)
	}
	return out
}

func ctTemplate(spec v1alpha1.JobMachineSpec) *v1alpha1.JobMachineTemplate {
	return &v1alpha1.JobMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "tpl", Namespace: ctNS},
		Spec:       v1alpha1.JobMachineTemplateSpec{Template: v1alpha1.JobMachineTemplateResource{Spec: spec}},
	}
}

func TestTemplateCapacityFromResources(t *testing.T) {
	out := reconcileTemplate(t, ctTemplate(v1alpha1.JobMachineSpec{
		Resources: &v1alpha1.MachineSizing{
			CPU: ctQuantity("4"), Memory: ctQuantity("16Gi"), Disk: ctQuantity("80Gi"),
			NodeInfo: &v1alpha1.NodeInfo{Architecture: "amd64", OperatingSystem: "linux"},
		},
	}))
	for name, want := range map[corev1.ResourceName]string{corev1.ResourceCPU: "4", corev1.ResourceMemory: "16Gi", corev1.ResourceEphemeralStorage: "80Gi"} {
		got, ok := out.Status.Capacity[name]
		if !ok || got.Cmp(*ctQuantity(want)) != 0 {
			t.Fatalf("capacity[%s] = %v (present=%t), want %s", name, got, ok, want)
		}
	}
	if out.Status.NodeInfo == nil || out.Status.NodeInfo.Architecture != "amd64" || out.Status.NodeInfo.OperatingSystem != "linux" {
		t.Fatalf("nodeInfo = %+v", out.Status.NodeInfo)
	}
}

func TestTemplateCapacityOnlyWhatIsKnown(t *testing.T) {
	out := reconcileTemplate(t, ctTemplate(v1alpha1.JobMachineSpec{Resources: &v1alpha1.MachineSizing{CPU: ctQuantity("2")}}))
	if len(out.Status.Capacity) != 1 {
		t.Fatalf("capacity = %v", out.Status.Capacity)
	}
	if _, ok := out.Status.Capacity[corev1.ResourceCPU]; !ok {
		t.Fatalf("capacity = %v", out.Status.Capacity)
	}
	if out.Status.NodeInfo != nil {
		t.Fatalf("nodeInfo = %+v", out.Status.NodeInfo)
	}
}

func TestTemplateFlavorOnlyLeavesStatusEmpty(t *testing.T) {
	out := reconcileTemplate(t, ctTemplate(v1alpha1.JobMachineSpec{Flavor: "medium"}))
	if len(out.Status.Capacity) != 0 || out.Status.NodeInfo != nil {
		t.Fatalf("status = %+v", out.Status)
	}
}

func TestTemplateStatusFollowsSpec(t *testing.T) {
	tpl := ctTemplate(v1alpha1.JobMachineSpec{Resources: &v1alpha1.MachineSizing{CPU: ctQuantity("2"), Memory: ctQuantity("4Gi")}})
	tpl.Status.Capacity = corev1.ResourceList{corev1.ResourceCPU: *ctQuantity("64"), corev1.ResourcePods: *ctQuantity("110")}
	tpl.Status.NodeInfo = &v1alpha1.NodeInfo{Architecture: "arm64"}
	out := reconcileTemplate(t, tpl)
	if got := out.Status.Capacity[corev1.ResourceCPU]; got.Cmp(*ctQuantity("2")) != 0 {
		t.Fatalf("stale capacity kept: %v", out.Status.Capacity)
	}
	if _, ok := out.Status.Capacity[corev1.ResourcePods]; ok {
		t.Fatalf("stale capacity kept: %v", out.Status.Capacity)
	}
	if out.Status.NodeInfo != nil {
		t.Fatalf("stale nodeInfo kept: %+v", out.Status.NodeInfo)
	}
}

func TestTemplatePausedIsSkipped(t *testing.T) {
	tpl := ctTemplate(v1alpha1.JobMachineSpec{Resources: &v1alpha1.MachineSizing{CPU: ctQuantity("2")}})
	tpl.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
	if out := reconcileTemplate(t, tpl); len(out.Status.Capacity) != 0 {
		t.Fatalf("paused template reconciled: %v", out.Status.Capacity)
	}
}
