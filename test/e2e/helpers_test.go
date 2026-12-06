//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// settings come from the environment, so that run.sh and a developer shell drive the same test.
type settings struct {
	kubeContext   string // management cluster context ("kind-<E2E_CLUSTER>" by default)
	clusterName   string // workload Cluster name
	namespace     string
	template      string // cluster template path
	k8sVersion    string
	vip           string // control-plane endpoint IP reserved for the cluster
	workers       int32
	cniManifest   string
	clusterctl    string
	kubectl       string
	docker        string
	artifactsDir  string
	skipDeletion  bool
	stepTimeout   time.Duration
	deleteTimeout time.Duration
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadSettings(t *testing.T) settings {
	t.Helper()
	s := settings{
		kubeContext:   getenv("E2E_KUBE_CONTEXT", "kind-"+getenv("E2E_CLUSTER", "capj-e2e")),
		clusterName:   getenv("E2E_CLUSTER_NAME", "fake"),
		namespace:     getenv("E2E_NAMESPACE", "e2e"),
		template:      getenv("E2E_TEMPLATE", "cluster-template-fake-infra.yaml"),
		k8sVersion:    getenv("E2E_K8S_VERSION", "v1.31.4"),
		vip:           os.Getenv("E2E_CONTROL_PLANE_ENDPOINT_IP"),
		workers:       1,
		cniManifest:   getenv("E2E_CNI_MANIFEST", "https://raw.githubusercontent.com/projectcalico/calico/v3.28.2/manifests/calico.yaml"),
		clusterctl:    getenv("E2E_CLUSTERCTL", "clusterctl"),
		kubectl:       getenv("E2E_KUBECTL", "kubectl"),
		docker:        getenv("E2E_DOCKER", "docker"),
		artifactsDir:  os.Getenv("E2E_ARTIFACTS"),
		skipDeletion:  os.Getenv("E2E_SKIP_DELETE") == "true",
		stepTimeout:   mustDuration(t, getenv("E2E_STEP_TIMEOUT", "20m")),
		deleteTimeout: mustDuration(t, getenv("E2E_DELETE_TIMEOUT", "15m")),
	}
	if s.vip == "" {
		t.Fatal("E2E_CONTROL_PLANE_ENDPOINT_IP is required: a free IP of the docker `kind` network (run.sh computes it)")
	}
	return s
}

func mustDuration(t *testing.T, v string) time.Duration {
	t.Helper()
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("invalid duration %q: %v", v, err)
	}
	return d
}

func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	must(clientgoscheme.AddToScheme(scheme))
	must(clusterv1.AddToScheme(scheme))
	must(infrav1.AddToScheme(scheme))
	return scheme
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func newManagementClient(t *testing.T, s settings) client.Client {
	t.Helper()
	cfg, err := config.GetConfigWithContext(s.kubeContext)
	if err != nil {
		t.Fatalf("loading kubeconfig context %q: %v", s.kubeContext, err)
	}
	c, err := client.New(cfg, client.Options{Scheme: newScheme()})
	if err != nil {
		t.Fatalf("creating the management cluster client: %v", err)
	}
	return c
}

// run executes a command and returns its combined output. Extra env entries are KEY=VALUE.
func run(ctx context.Context, stdin string, extraEnv []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out.String())
	}
	return out.String(), err
}

// eventually polls cond until it returns true, failing the test after timeout. The description
// and the last status message returned by cond are included in the failure.
func eventually(t *testing.T, desc string, timeout, interval time.Duration, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		ok, msg := cond()
		if ok {
			t.Logf("ok: %s", desc)
			return
		}
		last = msg
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s; last status: %s", timeout, desc, last)
		}
		time.Sleep(interval)
	}
}
