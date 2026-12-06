package v1alpha1

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestFormatNodeLabelsAndTaints(t *testing.T) {
	if got := FormatNodeLabels(nil); got != "" {
		t.Errorf("nil labels = %q", got)
	}
	if got, want := FormatNodeLabels(map[string]string{"b": "2", "a": "1", "empty": ""}), "a=1,b=2,empty="; got != want {
		t.Errorf("labels = %q, want %q", got, want)
	}
	if got := FormatNodeTaints(nil); got != "" {
		t.Errorf("nil taints = %q", got)
	}
	in := []NodeTaint{
		{Key: "b", Value: "x", Effect: corev1.TaintEffectNoSchedule},
		{Key: "a", Effect: corev1.TaintEffectNoSchedule},
		{Key: "a", Effect: corev1.TaintEffectNoExecute},
	}
	if got, want := FormatNodeTaints(in), "a=:NoExecute,a=:NoSchedule,b=x:NoSchedule"; got != want {
		t.Errorf("taints = %q, want %q", got, want)
	}
	if in[0].Key != "b" {
		t.Error("FormatNodeTaints must not reorder its input")
	}
}

func TestValidateNodeMetadataLabels(t *testing.T) {
	tests := []struct {
		key  string
		val  string
		want string // "" valid, else the error type
	}{
		{"workload", "batch", ""},
		{"example.com/tier", "gold", ""},
		{"node.cluster.x-k8s.io/pool", "a", ""},
		{"kubernetes.io/hostname", "h", ""},
		{"topology.kubernetes.io/zone", "dc-a", ""},
		{"node.kubernetes.io/instance-type", "m", ""},
		{"foo.node.kubernetes.io/x", "m", ""},
		{"kubelet.kubernetes.io/x", "m", ""},
		{"node-role.kubernetes.io/worker", "", "FieldValueForbidden"},
		{"node-restriction.kubernetes.io/x", "", "FieldValueForbidden"},
		{"kubernetes.io/other", "x", "FieldValueForbidden"},
		{"foo.k8s.io/x", "x", "FieldValueForbidden"},
		{"has space", "x", "FieldValueInvalid"},
		{"ok", "has space", "FieldValueInvalid"},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.val, func(t *testing.T) {
			errs := ValidateNodeMetadata(field.NewPath("l"), field.NewPath("t"), map[string]string{tt.key: tt.val}, nil)
			var got []string
			for _, e := range errs {
				got = append(got, string(e.Type))
			}
			if strings.Join(got, ",") != tt.want {
				t.Fatalf("got %v, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateNodeMetadataTaints(t *testing.T) {
	ok := []NodeTaint{
		{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoSchedule},
		{Key: "dedicated", Value: "batch", Effect: corev1.TaintEffectNoExecute},
		{Key: "example.com/gpu", Effect: corev1.TaintEffectPreferNoSchedule},
	}
	if errs := ValidateNodeMetadata(field.NewPath("l"), field.NewPath("t"), nil, ok); len(errs) != 0 {
		t.Fatalf("valid taints rejected: %v", errs)
	}
	bad := []NodeTaint{
		{Key: "-bad", Effect: corev1.TaintEffectNoSchedule},
		{Key: "b", Value: "no space", Effect: corev1.TaintEffectNoSchedule},
		{Key: "c", Effect: "Bogus"},
		{Key: "a", Effect: corev1.TaintEffectNoSchedule},
		{Key: "a", Effect: corev1.TaintEffectNoSchedule},
	}
	var got []string
	for _, e := range ValidateNodeMetadata(field.NewPath("l"), field.NewPath("t"), nil, bad) {
		got = append(got, string(e.Type)+":"+e.Field)
	}
	want := "FieldValueInvalid:t[0].key,FieldValueInvalid:t[1].value,FieldValueNotSupported:t[2].effect,FieldValueDuplicate:t[4]"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v\nwant %s", got, want)
	}
}
