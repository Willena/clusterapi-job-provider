// Package jobtemplates_test checks that the example JobTemplates stay valid: they must decode strictly
// into the v1alpha1.JobTemplate type, pass the provider's inline Job validation and have the names the
// clusterctl templates reference.
package jobtemplates_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/webhooks"
)

var expected = []string{
	"ansible-configure", "ansible-reset",
	"host-power-on", "host-power-off",
	"cloudbolt-order", "cloudbolt-decommission",
	"terraform-apply", "terraform-destroy",
	"fake-infra-order", "fake-infra-delete",
}

func TestJobTemplates(t *testing.T) {
	files, err := filepath.Glob("*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		t.Run(f, func(t *testing.T) {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var jt v1alpha1.JobTemplate
			if err := yaml.UnmarshalStrict(data, &jt); err != nil {
				t.Fatalf("strict decoding: %v", err)
			}
			if jt.Kind != "JobTemplate" || jt.APIVersion != v1alpha1.GroupVersion.String() {
				t.Fatalf("unexpected kind/apiVersion %s %s", jt.APIVersion, jt.Kind)
			}
			if want := strings.TrimSuffix(f, ".yaml"); jt.Name != want {
				t.Fatalf("metadata.name %q must match the file name %q", jt.Name, want)
			}
			seen[jt.Name] = true

			if errs := webhooks.ValidateInlineJob(field.NewPath("spec", "template"), &jt.Spec.Template); len(errs) > 0 {
				t.Fatalf("invalid Job: %v", errs)
			}
			pod := jt.Spec.Template.Spec.Template.Spec
			if len(pod.Containers) == 0 || len(pod.Containers[0].Command) == 0 {
				t.Fatal("the first container (the output container) needs a command")
			}
			if pod.RestartPolicy != "" && pod.RestartPolicy != corev1.RestartPolicyNever {
				t.Fatalf("restartPolicy must be Never, got %s", pod.RestartPolicy)
			}
			for k := range jt.Spec.DefaultParams {
				if k == "" || k != strings.ToLower(k) {
					t.Errorf("defaultParams key %q: use lower-case snake_case keys (they become CAPI_PARAM_<UPPER>)", k)
				}
			}
			for _, c := range pod.Containers {
				for _, e := range c.Env {
					if strings.HasPrefix(e.Name, "CAPI_") {
						t.Errorf("env %s: CAPI_* variables are injected by the controller", e.Name)
					}
				}
				for _, m := range c.VolumeMounts {
					switch m.MountPath {
					case "/run/capi/bootstrap", "/run/capi/state", "/run/capi/host-credentials":
						t.Errorf("mount %s is reserved for the controller", m.MountPath)
					}
				}
			}
		})
	}
	for _, name := range expected {
		if !seen[name] {
			t.Errorf("missing JobTemplate %s", name)
		}
	}
}
