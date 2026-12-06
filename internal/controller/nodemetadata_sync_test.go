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

func ctAutoscaled(extra map[string]string) map[string]string {
	a := map[string]string{autoscalerMinSizeAnnotation: "0", autoscalerMaxSizeAnnotation: "5"}
	for k, v := range extra {
		a[k] = v
	}
	return a
}

func ctMachineDeployment(name, tplName string, annos map[string]string) *clusterv1.MachineDeployment {
	md := &clusterv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ctNS, Annotations: annos}}
	md.Spec.Template.Spec.InfrastructureRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: v1alpha1.GroupVersion.Group, Kind: "JobMachineTemplate", Name: tplName,
	}
	return md
}

func ctNodeTemplate() *v1alpha1.JobMachineTemplate {
	return ctTemplate(v1alpha1.JobMachineSpec{
		Flavor:     "medium",
		NodeLabels: map[string]string{"workload": "batch", "tier": "gold"},
		NodeTaints: []v1alpha1.NodeTaint{{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoSchedule}},
	})
}

// reconcileNodeMetadata reconciles tpl twice (the second pass must be a no-op) and returns the named MachineDeployment.
func reconcileNodeMetadata(t *testing.T, tpl *v1alpha1.JobMachineTemplate, name string, objs ...client.Object) *clusterv1.MachineDeployment {
	t.Helper()
	c := ctClient(t, append([]client.Object{tpl}, objs...)...)
	r := &JobMachineTemplateReconciler{Client: c, Scheme: c.Scheme()}
	var versions []string
	for range 2 {
		if _, err := r.Reconcile(context.Background(), ctRequest(tpl.Name)); err != nil {
			t.Fatal(err)
		}
		md := &clusterv1.MachineDeployment{}
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ctNS, Name: name}, md); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, md.ResourceVersion)
	}
	if versions[0] != versions[1] {
		t.Fatalf("second reconcile changed the MachineDeployment (resourceVersion %s -> %s)", versions[0], versions[1])
	}
	md := &clusterv1.MachineDeployment{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ctNS, Name: name}, md); err != nil {
		t.Fatal(err)
	}
	return md
}

func TestNodeMetadataSyncedToAutoscaledMachineDeployment(t *testing.T) {
	md := reconcileNodeMetadata(t, ctNodeTemplate(), "md", ctMachineDeployment("md", "tpl", ctAutoscaled(nil)))
	if got, want := md.Annotations[autoscalerLabelsAnnotation], "tier=gold,workload=batch"; got != want {
		t.Errorf("labels annotation = %q, want %q", got, want)
	}
	if got, want := md.Annotations[autoscalerTaintsAnnotation], "dedicated=batch:NoSchedule"; got != want {
		t.Errorf("taints annotation = %q, want %q", got, want)
	}
	marker := parseSyncMarker(md.Annotations[v1alpha1.NodeMetadataSyncAnnotation])
	if marker["labels"] == "" || marker["taints"] == "" {
		t.Errorf("marker = %q", md.Annotations[v1alpha1.NodeMetadataSyncAnnotation])
	}
	if len(md.Spec.Template.Spec.Taints) != 0 || len(md.Spec.Template.Labels) != 0 {
		t.Errorf("the MachineDeployment template must not be modified: %+v", md.Spec.Template)
	}
}

func TestNodeMetadataNotSyncedWithoutAutoscaling(t *testing.T) {
	for name, annos := range map[string]map[string]string{
		"no annotations": nil,
		"min only":       {autoscalerMinSizeAnnotation: "0"},
		"max only":       {autoscalerMaxSizeAnnotation: "3"},
	} {
		t.Run(name, func(t *testing.T) {
			md := reconcileNodeMetadata(t, ctNodeTemplate(), "md", ctMachineDeployment("md", "tpl", annos))
			for _, k := range []string{autoscalerLabelsAnnotation, autoscalerTaintsAnnotation, v1alpha1.NodeMetadataSyncAnnotation} {
				if v, ok := md.Annotations[k]; ok {
					t.Errorf("%s = %q must not be set", k, v)
				}
			}
		})
	}
}

func TestNodeMetadataOnlyReferencingMachineDeployments(t *testing.T) {
	other := ctMachineDeployment("other", "other-tpl", ctAutoscaled(nil))
	md := reconcileNodeMetadata(t, ctNodeTemplate(), "other", other)
	if _, ok := md.Annotations[autoscalerLabelsAnnotation]; ok {
		t.Fatalf("a MachineDeployment of another template was patched: %v", md.Annotations)
	}
}

func TestNodeMetadataPausedMachineDeploymentIsSkipped(t *testing.T) {
	md := reconcileNodeMetadata(t, ctNodeTemplate(), "md",
		ctMachineDeployment("md", "tpl", ctAutoscaled(map[string]string{clusterv1.PausedAnnotation: ""})))
	if _, ok := md.Annotations[autoscalerLabelsAnnotation]; ok {
		t.Fatalf("a paused MachineDeployment was patched: %v", md.Annotations)
	}
}

func TestNodeMetadataHandSetAnnotationWins(t *testing.T) {
	md := reconcileNodeMetadata(t, ctNodeTemplate(), "md", ctMachineDeployment("md", "tpl",
		ctAutoscaled(map[string]string{autoscalerLabelsAnnotation: "mine=1"})))
	if got := md.Annotations[autoscalerLabelsAnnotation]; got != "mine=1" {
		t.Errorf("hand-set labels annotation overwritten: %q", got)
	}
	marker := parseSyncMarker(md.Annotations[v1alpha1.NodeMetadataSyncAnnotation])
	if _, ok := marker["labels"]; ok {
		t.Errorf("labels must not be tracked: %v", marker)
	}
	// The field that was free is still synced.
	if got := md.Annotations[autoscalerTaintsAnnotation]; got != "dedicated=batch:NoSchedule" {
		t.Errorf("taints annotation = %q", got)
	}
}

func TestNodeMetadataMachineDeploymentWinsOverTemplate(t *testing.T) {
	md := ctMachineDeployment("md", "tpl", ctAutoscaled(nil))
	md.Spec.Template.Labels = map[string]string{
		"node.cluster.x-k8s.io/workload": "ignored-prefix-differs",
		"workload":                       "not-propagated",
		"node-role.kubernetes.io/worker": "",
	}
	md.Spec.Template.Spec.Taints = []clusterv1.MachineTaint{
		{Key: "dedicated", Value: "md-wins", Effect: corev1.TaintEffectNoSchedule, Propagation: clusterv1.MachineTaintPropagationAlways},
		{Key: "only-md", Effect: corev1.TaintEffectNoExecute, Propagation: clusterv1.MachineTaintPropagationAlways},
	}
	tpl := ctTemplate(v1alpha1.JobMachineSpec{
		Flavor:     "medium",
		NodeLabels: map[string]string{"workload": "template", "node.cluster.x-k8s.io/workload": "template"},
		NodeTaints: []v1alpha1.NodeTaint{
			{Key: "dedicated", Value: "template", Effect: corev1.TaintEffectNoSchedule},
			{Key: "dedicated", Value: "template", Effect: corev1.TaintEffectNoExecute},
		},
	})
	out := reconcileNodeMetadata(t, tpl, "md", md)

	// Only the labels the MachineDeployment propagates to the Node override the template.
	wantLabels := "node-role.kubernetes.io/worker=,node.cluster.x-k8s.io/workload=ignored-prefix-differs,workload=template"
	if got := out.Annotations[autoscalerLabelsAnnotation]; got != wantLabels {
		t.Errorf("labels annotation = %q, want %q", got, wantLabels)
	}
	// Same key and effect: the MachineDeployment wins. Other effect: the template stays. Taint only on the MachineDeployment is kept.
	wantTaints := "dedicated=template:NoExecute,dedicated=md-wins:NoSchedule,only-md=:NoExecute"
	if got := out.Annotations[autoscalerTaintsAnnotation]; got != wantTaints {
		t.Errorf("taints annotation = %q, want %q", got, wantTaints)
	}
}

func TestNodeMetadataFollowsMachineDeploymentChanges(t *testing.T) {
	tpl := ctNodeTemplate()
	md := ctMachineDeployment("md", "tpl", ctAutoscaled(nil))
	c := ctClient(t, tpl, md)
	r := &JobMachineTemplateReconciler{Client: c, Scheme: c.Scheme()}
	reconcile := func() *clusterv1.MachineDeployment {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), ctRequest("tpl")); err != nil {
			t.Fatal(err)
		}
		out := &clusterv1.MachineDeployment{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(md), out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := reconcile()
	if got := out.Annotations[autoscalerTaintsAnnotation]; got != "dedicated=batch:NoSchedule" {
		t.Fatalf("taints annotation = %q", got)
	}

	out.Spec.Template.Spec.Taints = []clusterv1.MachineTaint{
		{Key: "dedicated", Value: "changed", Effect: corev1.TaintEffectNoSchedule, Propagation: clusterv1.MachineTaintPropagationAlways},
	}
	if err := c.Update(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	if got := reconcile().Annotations[autoscalerTaintsAnnotation]; got != "dedicated=changed:NoSchedule" {
		t.Fatalf("managed annotation did not follow the MachineDeployment: %q", got)
	}
}

func TestNodeMetadataEditedManagedAnnotationBecomesUserOwned(t *testing.T) {
	tpl := ctNodeTemplate()
	md := ctMachineDeployment("md", "tpl", ctAutoscaled(nil))
	c := ctClient(t, tpl, md)
	r := &JobMachineTemplateReconciler{Client: c, Scheme: c.Scheme()}
	if _, err := r.Reconcile(context.Background(), ctRequest("tpl")); err != nil {
		t.Fatal(err)
	}
	out := &clusterv1.MachineDeployment{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(md), out); err != nil {
		t.Fatal(err)
	}
	out.Annotations[autoscalerLabelsAnnotation] = "edited=by-user"
	if err := c.Update(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := r.Reconcile(context.Background(), ctRequest("tpl")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(md), out); err != nil {
		t.Fatal(err)
	}
	if got := out.Annotations[autoscalerLabelsAnnotation]; got != "edited=by-user" {
		t.Errorf("edited annotation overwritten: %q", got)
	}
	if _, ok := parseSyncMarker(out.Annotations[v1alpha1.NodeMetadataSyncAnnotation])["labels"]; ok {
		t.Errorf("edited annotation still tracked: %q", out.Annotations[v1alpha1.NodeMetadataSyncAnnotation])
	}
}

func TestNodeMetadataRemovedWhenMachineDeploymentMovesToTemplateWithoutMetadata(t *testing.T) {
	synced := syncAnnotations(ctAutoscaled(nil), "workload=batch", "dedicated=batch:NoSchedule")
	if synced[v1alpha1.NodeMetadataSyncAnnotation] == "" {
		t.Fatal("setup: marker missing")
	}
	bare := ctTemplate(v1alpha1.JobMachineSpec{Flavor: "medium"})
	bare.Name = "bare"
	md := reconcileNodeMetadata(t, bare, "md", ctMachineDeployment("md", "bare", synced))
	for _, k := range []string{autoscalerLabelsAnnotation, autoscalerTaintsAnnotation, v1alpha1.NodeMetadataSyncAnnotation} {
		if v, ok := md.Annotations[k]; ok {
			t.Errorf("%s = %q must have been removed", k, v)
		}
	}
	if md.Annotations[autoscalerMinSizeAnnotation] != "0" || md.Annotations[autoscalerMaxSizeAnnotation] != "5" {
		t.Errorf("autoscaler size annotations must be kept: %v", md.Annotations)
	}
}

func TestNodeMetadataTemplateWithoutMetadataLeavesMachineDeploymentAlone(t *testing.T) {
	annos := ctAutoscaled(map[string]string{autoscalerLabelsAnnotation: "mine=1", autoscalerTaintsAnnotation: "x=y:NoSchedule"})
	bare := ctTemplate(v1alpha1.JobMachineSpec{Flavor: "medium"})
	md := reconcileNodeMetadata(t, bare, "md", ctMachineDeployment("md", "tpl", annos))
	if md.Annotations[autoscalerLabelsAnnotation] != "mine=1" || md.Annotations[autoscalerTaintsAnnotation] != "x=y:NoSchedule" {
		t.Fatalf("annotations changed: %v", md.Annotations)
	}
	if _, ok := md.Annotations[v1alpha1.NodeMetadataSyncAnnotation]; ok {
		t.Fatalf("marker must not be set: %v", md.Annotations)
	}
}

func TestTemplateForMachineDeployment(t *testing.T) {
	got := templateForMachineDeployment(context.Background(), ctMachineDeployment("md", "tpl", nil))
	if len(got) != 1 || got[0].Name != "tpl" || got[0].Namespace != ctNS {
		t.Fatalf("requests = %v", got)
	}
	foreign := ctMachineDeployment("md", "tpl", nil)
	foreign.Spec.Template.Spec.InfrastructureRef.APIGroup = "infrastructure.example.com"
	if got := templateForMachineDeployment(context.Background(), foreign); len(got) != 0 {
		t.Fatalf("a foreign infrastructureRef must not be mapped: %v", got)
	}
	if got := templateForMachineDeployment(context.Background(), &clusterv1.Machine{}); len(got) != 0 {
		t.Fatalf("not a MachineDeployment: %v", got)
	}
}
