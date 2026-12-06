//go:build e2e

// Package e2e is the end-to-end test of the provider. It needs a management cluster with CAPI core, CABPK, KCP
// and this provider installed, and the fake-infra JobTemplates in the test namespace. test/e2e/run.sh sets
// all of that up (kind + clusterctl) and runs this test. See test/e2e/README.md.
//
//	go test -tags e2e ./test/e2e/... -timeout 60m -v
package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

const poll = 10 * time.Second

func TestFakeInfraCluster(t *testing.T) {
	ctx := context.Background()
	s := loadSettings(t)
	mgmt := newManagementClient(t, s)
	key := client.ObjectKey{Namespace: s.namespace, Name: s.clusterName}
	t.Cleanup(func() { collectDiagnostics(t, mgmt, s) })

	// 1. Render the template with clusterctl and apply it.
	rendered, err := run(ctx, "", []string{
		"CLUSTER_NAME=" + s.clusterName,
		"NAMESPACE=" + s.namespace,
		"KUBERNETES_VERSION=" + s.k8sVersion,
		"CONTROL_PLANE_ENDPOINT_IP=" + s.vip,
		"CONTROL_PLANE_MACHINE_COUNT=1",
		fmt.Sprintf("WORKER_MACHINE_COUNT=%d", s.workers),
	}, s.clusterctl, "generate", "yaml", "--from", s.template)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := run(ctx, rendered, nil, s.kubectl, "--context", s.kubeContext, "apply", "-f", "-"); err != nil {
		t.Fatalf("applying the cluster: %v", err)
	} else {
		t.Log(out)
	}

	// 2. Infrastructure provisioned, then control plane initialized.
	eventually(t, "Cluster infrastructure provisioned", 5*time.Minute, poll, func() (bool, string) {
		var c clusterv1.Cluster
		if err := mgmt.Get(ctx, key, &c); err != nil {
			return false, err.Error()
		}
		ok := c.Status.Initialization.InfrastructureProvisioned != nil && *c.Status.Initialization.InfrastructureProvisioned
		return ok, "infrastructureProvisioned=false"
	})
	eventually(t, "Cluster control plane initialized", s.stepTimeout, poll, func() (bool, string) {
		var c clusterv1.Cluster
		if err := mgmt.Get(ctx, key, &c); err != nil {
			return false, err.Error()
		}
		ok := c.Status.Initialization.ControlPlaneInitialized != nil && *c.Status.Initialization.ControlPlaneInitialized
		return ok, describeJobMachines(ctx, mgmt, s)
	})

	// 3. CNI in the workload cluster, otherwise nodes never become Ready.
	kubeconfig := writeWorkloadKubeconfig(ctx, t, mgmt, s)
	eventually(t, "CNI applied to the workload cluster", 5*time.Minute, poll, func() (bool, string) {
		out, err := run(ctx, "", nil, s.kubectl, "--kubeconfig", kubeconfig, "apply", "-f", s.cniManifest)
		if err != nil {
			return false, err.Error()
		}
		return true, out
	})
	workload := newWorkloadClient(t, kubeconfig)

	// 4. All machines Running, nodes Ready with the deterministic provider ID.
	expected := int(1 + s.workers)
	waitMachines(ctx, t, mgmt, s, expected)
	waitNodes(ctx, t, workload, s, expected)
	checkJobMachines(ctx, t, mgmt, s, expected)
	checkContainers(ctx, t, s, expected)

	// 5. Scale the MachineDeployment up.
	scaleMachineDeployment(ctx, t, mgmt, client.ObjectKey{Namespace: s.namespace, Name: s.clusterName + "-md-0"}, int32(s.workers)+1)
	expected++
	waitMachines(ctx, t, mgmt, s, expected)
	waitNodes(ctx, t, workload, s, expected)
	checkJobMachines(ctx, t, mgmt, s, expected)
	checkContainers(ctx, t, s, expected)

	// 6. Delete the cluster: Machines, JobMachines and the "VMs" must all go away.
	if s.skipDeletion {
		t.Log("E2E_SKIP_DELETE=true: leaving the cluster in place")
		return
	}
	if err := mgmt.Delete(ctx, &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: s.clusterName}}); err != nil {
		t.Fatalf("deleting the cluster: %v", err)
	}
	eventually(t, "Cluster deleted", s.deleteTimeout, poll, func() (bool, string) {
		var c clusterv1.Cluster
		err := mgmt.Get(ctx, key, &c)
		if apierrors.IsNotFound(err) {
			return true, ""
		}
		return false, describeJobMachines(ctx, mgmt, s)
	})
	var jms infrav1.JobMachineList
	if err := mgmt.List(ctx, &jms, client.InNamespace(s.namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: s.clusterName}); err != nil {
		t.Fatal(err)
	}
	if len(jms.Items) != 0 {
		t.Fatalf("%d JobMachines left after the cluster was deleted", len(jms.Items))
	}
	checkContainers(ctx, t, s, 0)
}

func machines(ctx context.Context, c client.Client, s settings) ([]clusterv1.Machine, error) {
	var list clusterv1.MachineList
	err := c.List(ctx, &list, client.InNamespace(s.namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: s.clusterName})
	return list.Items, err
}

func waitMachines(ctx context.Context, t *testing.T, c client.Client, s settings, want int) {
	t.Helper()
	eventually(t, fmt.Sprintf("%d Machines Running", want), s.stepTimeout, poll, func() (bool, string) {
		ms, err := machines(ctx, c, s)
		if err != nil {
			return false, err.Error()
		}
		running := 0
		var phases []string
		for _, m := range ms {
			phases = append(phases, m.Name+"="+m.Status.Phase)
			if m.Status.Phase == string(clusterv1.MachinePhaseRunning) {
				running++
			}
		}
		return running == want && len(ms) == want, fmt.Sprintf("machines: %s; %s", strings.Join(phases, ","), describeJobMachines(ctx, c, s))
	})
}

func waitNodes(ctx context.Context, t *testing.T, workload client.Client, s settings, want int) {
	t.Helper()
	eventually(t, fmt.Sprintf("%d workload Nodes Ready with provider ID job://%s/<machine>", want, s.namespace), s.stepTimeout, poll, func() (bool, string) {
		var nodes corev1.NodeList
		if err := workload.List(ctx, &nodes); err != nil {
			return false, err.Error()
		}
		ready := 0
		var notes []string
		for _, n := range nodes.Items {
			wantID := fmt.Sprintf("job://%s/%s", s.namespace, n.Name)
			if n.Spec.ProviderID != wantID {
				notes = append(notes, fmt.Sprintf("%s providerID=%q want %q", n.Name, n.Spec.ProviderID, wantID))
				continue
			}
			for _, cond := range n.Status.Conditions {
				if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
					ready++
				}
			}
		}
		return ready == want && len(nodes.Items) == want, fmt.Sprintf("%d/%d ready; %s", ready, len(nodes.Items), strings.Join(notes, "; "))
	})
}

func checkJobMachines(ctx context.Context, t *testing.T, c client.Client, s settings, want int) {
	t.Helper()
	var list infrav1.JobMachineList
	if err := c.List(ctx, &list, client.InNamespace(s.namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: s.clusterName}); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != want {
		t.Fatalf("want %d JobMachines, got %d", want, len(list.Items))
	}
	for _, jm := range list.Items {
		if jm.Status.Initialization.Provisioned == nil || !*jm.Status.Initialization.Provisioned {
			t.Errorf("JobMachine %s: initialization.provisioned is not true", jm.Name)
		}
		if !strings.HasPrefix(jm.Spec.ProviderID, "job://"+jm.Namespace+"/") {
			t.Errorf("JobMachine %s: providerID %q, want job://%s/<machine-name>", jm.Name, jm.Spec.ProviderID, jm.Namespace)
		}
		if len(jm.Status.Addresses) == 0 {
			t.Errorf("JobMachine %s: no addresses", jm.Name)
		}
		if !conditionTrue(jm.Status.Conditions, infrav1.ReadyCondition) {
			t.Errorf("JobMachine %s: Ready is not True: %s", jm.Name, describeConditions(jm.Status.Conditions))
		}
		for _, st := range jm.Status.Steps {
			if st.Stage == infrav1.CreateStage && st.Phase != infrav1.StepSucceeded {
				t.Errorf("JobMachine %s: step %s is %s", jm.Name, st.Name, st.Phase)
			}
		}
	}
}

func conditionTrue(conds []metav1.Condition, typ string) bool {
	for _, c := range conds {
		if c.Type == typ {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

func describeConditions(conds []metav1.Condition) string {
	var parts []string
	for _, c := range conds {
		parts = append(parts, fmt.Sprintf("%s=%s(%s: %s)", c.Type, c.Status, c.Reason, c.Message))
	}
	return strings.Join(parts, " ")
}

func describeJobMachines(ctx context.Context, c client.Client, s settings) string {
	var list infrav1.JobMachineList
	if err := c.List(ctx, &list, client.InNamespace(s.namespace)); err != nil {
		return err.Error()
	}
	var parts []string
	for _, jm := range list.Items {
		parts = append(parts, fmt.Sprintf("JobMachine %s: %s", jm.Name, describeConditions(jm.Status.Conditions)))
	}
	return strings.Join(parts, " | ")
}

// checkContainers asserts the number of fake "VMs" (kind node containers) of the cluster through the Docker CLI.
func checkContainers(ctx context.Context, t *testing.T, s settings, want int) {
	t.Helper()
	out, err := run(ctx, "", nil, s.docker, "ps", "-a", "--filter", "label=capi-cluster-name="+s.clusterName, "--format", "{{.Names}}")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(out)
	if len(got) != want {
		t.Fatalf("want %d fake-infra containers for cluster %s, got %d: %v", want, s.clusterName, len(got), got)
	}
}

func scaleMachineDeployment(ctx context.Context, t *testing.T, c client.Client, key client.ObjectKey, replicas int32) {
	t.Helper()
	var md clusterv1.MachineDeployment
	if err := c.Get(ctx, key, &md); err != nil {
		t.Fatal(err)
	}
	patch := client.MergeFrom(md.DeepCopy())
	md.Spec.Replicas = &replicas
	if err := c.Patch(ctx, &md, patch); err != nil {
		t.Fatalf("scaling %s to %d: %v", key.Name, replicas, err)
	}
	t.Logf("scaled %s to %d", key.Name, replicas)
}

func writeWorkloadKubeconfig(ctx context.Context, t *testing.T, c client.Client, s settings) string {
	t.Helper()
	var secret corev1.Secret
	eventually(t, "workload kubeconfig Secret", 5*time.Minute, poll, func() (bool, string) {
		err := c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: s.clusterName + "-kubeconfig"}, &secret)
		if err != nil {
			return false, err.Error()
		}
		return len(secret.Data["value"]) > 0, "empty"
	})
	path := filepath.Join(t.TempDir(), "workload.kubeconfig")
	if err := os.WriteFile(path, secret.Data["value"], 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newWorkloadClient(t *testing.T, kubeconfig string) client.Client {
	t.Helper()
	data, err := os.ReadFile(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err != nil {
		t.Fatalf("parsing the workload kubeconfig: %v", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: newScheme()})
	if err != nil {
		t.Fatalf("creating the workload client: %v", err)
	}
	return c
}

// collectDiagnostics dumps the provider objects into E2E_ARTIFACTS (when set) so that CI can upload them.
func collectDiagnostics(t *testing.T, c client.Client, s settings) {
	if s.artifactsDir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := os.MkdirAll(s.artifactsDir, 0o755); err != nil {
		t.Logf("artifacts: %v", err)
		return
	}
	for _, kind := range []string{"clusters.cluster.x-k8s.io", "machines.cluster.x-k8s.io", "jobclusters", "jobmachines", "jobhosts", "jobs.batch", "pods"} {
		out, _ := run(ctx, "", nil, s.kubectl, "--context", s.kubeContext, "-n", s.namespace, "get", kind, "-o", "yaml")
		_ = os.WriteFile(filepath.Join(s.artifactsDir, strings.ReplaceAll(kind, ".", "_")+".yaml"), []byte(out), 0o644)
	}
	logs, _ := run(ctx, "", nil, s.kubectl, "--context", s.kubeContext, "-n", "capj-system", "logs", "deploy/capj-controller-manager", "--tail=-1")
	_ = os.WriteFile(filepath.Join(s.artifactsDir, "provider-manager.log"), []byte(logs), 0o644)
	jobLogs, _ := run(ctx, "", nil, s.kubectl, "--context", s.kubeContext, "-n", s.namespace, "logs", "-l", infrav1.StageLabel, "--tail=-1", "--prefix", "--all-containers")
	_ = os.WriteFile(filepath.Join(s.artifactsDir, "step-jobs.log"), []byte(jobLogs), 0o644)
}
