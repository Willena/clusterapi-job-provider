package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
)

// startEnvtest starts a real kube-apiserver with the provider CRDs and the CAPI Cluster and Machine CRDs.
// It skips the test unless KUBEBUILDER_ASSETS is set (for example from `bin/setup-envtest use -p path`) and
// CAPI_CRD_DIR points to the CAPI core CRDs (<cluster-api module>/core/config/crd/bases).
func startEnvtest(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" || os.Getenv("CAPI_CRD_DIR") == "" {
		t.Skip("KUBEBUILDER_ASSETS and CAPI_CRD_DIR are not set")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), os.Getenv("CAPI_CRD_DIR")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: ctScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestEnvtestJobMachineLifecycle runs the JobMachine reconciler against a real API server (CRD validation, status
// subresource, patch helper, finalizers) with a fake step runner and the real pool.
func TestEnvtestJobMachineLifecycle(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: ctNS}}
	cluster.Spec.Paused = ptr.To(false)
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	if err := c.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: ctNS, Labels: map[string]string{clusterv1.ClusterNameLabel: "c1"}},
		Spec: clusterv1.MachineSpec{
			ClusterName: "c1",
			Bootstrap:   clusterv1.Bootstrap{DataSecretName: ptr.To("m1-bootstrap")},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: v1alpha1.GroupVersion.Group, Kind: "JobMachine", Name: "m1",
			},
		},
	}
	if err := c.Create(ctx, machine); err != nil {
		t.Fatal(err)
	}

	host := &v1alpha1.JobHost{
		ObjectMeta: metav1.ObjectMeta{Name: "host21", Namespace: ctNS, Labels: map[string]string{"pool": "a"}},
		Spec: v1alpha1.JobHostSpec{
			FailureDomain: "dc-h",
			Addresses:     []clusterv1.MachineAddress{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.21"}},
		},
	}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}

	step := v1alpha1.Step{Name: "configure", TemplateRef: &corev1.LocalObjectReference{Name: "ansible"}}
	jm := &v1alpha1.JobMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "m1", Namespace: ctNS, Labels: map[string]string{clusterv1.ClusterNameLabel: "c1"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: "m1", UID: machine.UID}},
		},
		Spec: v1alpha1.JobMachineSpec{
			HostSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "a"}},
			Create:       []v1alpha1.Step{step},
			Delete:       []v1alpha1.Step{{Name: "reset", TemplateRef: &corev1.LocalObjectReference{Name: "ansible"}}},
		},
	}
	if err := c.Create(ctx, jm); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{}
	runner.reconcile = func(call int, req engine.Request) (engine.Result, error) {
		if req.Stage == v1alpha1.CreateStage {
			return engine.Result{
				Done:     true,
				Statuses: []v1alpha1.StepStatus{{Name: "configure", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepSucceeded, Attempts: 1}},
				Completed: []engine.CompletedStep{{Name: "configure", Output: engine.StepOutput{
					Outputs:   map[string]string{"k": "v"},
					Resources: &engine.ReportedResources{CPU: ctQuantity("4"), Memory: ctQuantity("8Gi")},
				}}},
			}, nil
		}
		return engine.Result{Done: true, Statuses: req.Statuses}, nil
	}
	r := &JobMachineReconciler{Client: c, Scheme: c.Scheme(), Steps: runner}

	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(jm)}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}
	get := func() *v1alpha1.JobMachine {
		t.Helper()
		out := &v1alpha1.JobMachine{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(jm), out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// The first pass writes the Paused condition, the second does the work.
	reconcile()
	reconcile()
	got := get()
	if !slices.Contains(got.Finalizers, v1alpha1.JobMachineFinalizer) {
		t.Fatalf("finalizers = %v", got.Finalizers)
	}
	ctExpectCondition(t, got.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)
	ctExpectCondition(t, got.Status.Conditions, v1alpha1.HostClaimedCondition, metav1.ConditionTrue, v1alpha1.HostClaimedReason)
	ctExpectCondition(t, got.Status.Conditions, v1alpha1.StepsCompletedCondition, metav1.ConditionTrue, v1alpha1.StepsSucceededReason)
	if got.Spec.ProviderID != "job://default/m1" || !ptr.Deref(got.Status.Initialization.Provisioned, false) {
		t.Fatalf("providerID=%q status=%+v", got.Spec.ProviderID, got.Status)
	}
	if got.Status.Outputs["configure"]["k"] != "v" || got.Status.Resources == nil || len(got.Status.Steps) != 1 {
		t.Fatalf("status = %+v", got.Status)
	}
	if len(got.Status.Addresses) != 1 || got.Status.FailureDomain != "dc-a" && got.Status.FailureDomain != "dc-h" {
		t.Fatalf("addresses=%v failureDomain=%q", got.Status.Addresses, got.Status.FailureDomain)
	}
	h := &v1alpha1.JobHost{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(host), h); err != nil {
		t.Fatal(err)
	}
	if h.Status.Phase != v1alpha1.HostClaimed || h.Status.ClaimRef == nil || h.Status.ClaimRef.UID != got.UID {
		t.Fatalf("host = %+v", h.Status)
	}

	// Deletion.
	if err := c.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(ctx, client.ObjectKeyFromObject(jm), &v1alpha1.JobMachine{}); !apierrors.IsNotFound(err) {
		t.Fatalf("JobMachine still there: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(host), h); err != nil {
		t.Fatal(err)
	}
	if h.Status.Phase != v1alpha1.HostAvailable || h.Status.ClaimRef != nil {
		t.Fatalf("host not released: %+v", h.Status)
	}
}

// TestEnvtestJobClusterAndTemplate checks the JobCluster and JobMachineTemplate reconcilers against a real API server.
func TestEnvtestJobClusterAndTemplate(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2", Namespace: ctNS}}
	cluster.Spec.Paused = ptr.To(false)
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	jc := &v1alpha1.JobCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: "c2", Namespace: ctNS,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: "c2", UID: cluster.UID}},
		},
		Spec: v1alpha1.JobClusterSpec{
			FailureDomains: []clusterv1.FailureDomain{{Name: "dc-a", ControlPlane: ptr.To(true)}},
			Create:         []v1alpha1.Step{ctStep("reserve-vip")},
		},
	}
	if err := c.Create(ctx, jc); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{reconcile: func(call int, req engine.Request) (engine.Result, error) {
		return engine.Result{
			Done:     true,
			Statuses: []v1alpha1.StepStatus{{Name: "reserve-vip", Stage: v1alpha1.CreateStage, Phase: v1alpha1.StepSucceeded}},
			Completed: []engine.CompletedStep{{Name: "reserve-vip", Output: engine.StepOutput{
				ControlPlaneEndpoint: &clusterv1.APIEndpoint{Host: "10.0.0.5", Port: 6443},
			}}},
		}, nil
	}}
	r := &JobClusterReconciler{Client: c, Scheme: c.Scheme(), Steps: runner}
	for range 2 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(jc)}); err != nil {
			t.Fatal(err)
		}
	}
	got := &v1alpha1.JobCluster{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(jc), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.ControlPlaneEndpoint.Host != "10.0.0.5" || !ptr.Deref(got.Status.Initialization.Provisioned, false) || len(got.Status.FailureDomains) != 1 {
		t.Fatalf("spec=%+v status=%+v", got.Spec, got.Status)
	}
	ctExpectCondition(t, got.Status.Conditions, v1alpha1.ReadyCondition, metav1.ConditionTrue, v1alpha1.ReadyReason)

	tpl := ctTemplate(v1alpha1.JobMachineSpec{Resources: &v1alpha1.MachineSizing{
		CPU: ctQuantity("4"), Memory: ctQuantity("16Gi"), Disk: ctQuantity("80Gi"),
		NodeInfo: &v1alpha1.NodeInfo{Architecture: "amd64", OperatingSystem: "linux"},
	}})
	if err := c.Create(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	tr := &JobMachineTemplateReconciler{Client: c, Scheme: c.Scheme()}
	if _, err := tr.Reconcile(ctx, ctRequest(tpl.Name)); err != nil {
		t.Fatal(err)
	}
	gotTpl := &v1alpha1.JobMachineTemplate{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(tpl), gotTpl); err != nil {
		t.Fatal(err)
	}
	if len(gotTpl.Status.Capacity) != 3 || gotTpl.Status.NodeInfo == nil || gotTpl.Status.NodeInfo.Architecture != "amd64" {
		t.Fatalf("template status = %+v", gotTpl.Status)
	}
}

// TestEnvtestNodeMetadataSync checks the CRD schema of nodeLabels and nodeTaints and the annotation sync with a
// real merge patch on a MachineDeployment.
func TestEnvtestNodeMetadataSync(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	bad := ctTemplate(v1alpha1.JobMachineSpec{
		Flavor:     "m",
		NodeTaints: []v1alpha1.NodeTaint{{Key: "a", Effect: "Bogus"}},
	})
	bad.Name = "bad-effect"
	if err := c.Create(ctx, bad); err == nil {
		t.Fatal("the CRD must reject an unknown taint effect")
	}

	tpl := ctNodeTemplate()
	tpl.Name = "nodemeta"
	if err := c.Create(ctx, tpl); err != nil {
		t.Fatal(err)
	}

	md := &clusterv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{
		Name: "nodemeta-md", Namespace: ctNS, Annotations: ctAutoscaled(nil),
	}}
	md.Spec.ClusterName = "c3"
	md.Spec.Selector = metav1.LabelSelector{MatchLabels: map[string]string{"md": "nodemeta"}}
	md.Spec.Template.Labels = map[string]string{"md": "nodemeta", "node.cluster.x-k8s.io/zone": "a"}
	md.Spec.Template.Spec.ClusterName = "c3"
	md.Spec.Template.Spec.Bootstrap.DataSecretName = ptr.To("bootstrap")
	md.Spec.Template.Spec.InfrastructureRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: v1alpha1.GroupVersion.Group, Kind: "JobMachineTemplate", Name: tpl.Name,
	}
	if err := c.Create(ctx, md); err != nil {
		t.Fatal(err)
	}

	tr := &JobMachineTemplateReconciler{Client: c, Scheme: c.Scheme()}
	for range 2 {
		if _, err := tr.Reconcile(ctx, ctRequest(tpl.Name)); err != nil {
			t.Fatal(err)
		}
	}
	got := &clusterv1.MachineDeployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(md), got); err != nil {
		t.Fatal(err)
	}
	if want := "node.cluster.x-k8s.io/zone=a,tier=gold,workload=batch"; got.Annotations[autoscalerLabelsAnnotation] != want {
		t.Errorf("labels annotation = %q, want %q", got.Annotations[autoscalerLabelsAnnotation], want)
	}
	if want := "dedicated=batch:NoSchedule"; got.Annotations[autoscalerTaintsAnnotation] != want {
		t.Errorf("taints annotation = %q, want %q", got.Annotations[autoscalerTaintsAnnotation], want)
	}
	if got.Annotations[autoscalerMinSizeAnnotation] != "0" || got.Annotations[autoscalerMaxSizeAnnotation] != "5" {
		t.Errorf("autoscaler size annotations lost: %v", got.Annotations)
	}
}
