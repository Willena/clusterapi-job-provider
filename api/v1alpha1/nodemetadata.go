package v1alpha1

import (
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// FormatNodeLabels renders labels as "k=v,k=v", sorted by key. It is the format of the kubelet --node-labels flag
// and of the cluster-autoscaler capacity.cluster-autoscaler.kubernetes.io/labels annotation.
func FormatNodeLabels(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	return strings.Join(parts, ",")
}

// FormatNodeTaints renders taints as "k=v:Effect,k=v:Effect", sorted by key then effect. The "=" is always
// present, so an empty value gives "k=:Effect". It is the format of the kubelet --register-with-taints flag
// and of the cluster-autoscaler capacity.cluster-autoscaler.kubernetes.io/taints annotation.
func FormatNodeTaints(taints []NodeTaint) string {
	sorted := append([]NodeTaint(nil), taints...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Key != sorted[j].Key {
			return sorted[i].Key < sorted[j].Key
		}
		return sorted[i].Effect < sorted[j].Effect
	})
	parts := make([]string, 0, len(sorted))
	for _, t := range sorted {
		parts = append(parts, t.Key+"="+t.Value+":"+string(t.Effect))
	}
	return strings.Join(parts, ",")
}

// kubeletAllowedLabels are the labels of the kubernetes.io and k8s.io namespaces a kubelet may set on itself
// (k8s.io/kubelet/pkg/apis, KubeletLabels).
var kubeletAllowedLabels = map[string]bool{
	"kubernetes.io/hostname":                   true,
	"kubernetes.io/arch":                       true,
	"kubernetes.io/os":                         true,
	"beta.kubernetes.io/instance-type":         true,
	"beta.kubernetes.io/arch":                  true,
	"beta.kubernetes.io/os":                    true,
	"failure-domain.beta.kubernetes.io/zone":   true,
	"failure-domain.beta.kubernetes.io/region": true,
	"topology.kubernetes.io/zone":              true,
	"topology.kubernetes.io/region":            true,
}

func inDomain(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// isKubeletLabel mirrors the node restriction of the kubelet: a label outside the kubernetes.io and k8s.io
// namespaces is allowed, so is kubelet.kubernetes.io, node.kubernetes.io and their subdomains, and a short list of
// well-known labels.
func isKubeletLabel(key string) bool {
	host, _, found := strings.Cut(key, "/")
	if !found {
		return true
	}
	if !inDomain(host, "kubernetes.io") && !inDomain(host, "k8s.io") {
		return true
	}
	if inDomain(host, "kubelet.kubernetes.io") || inDomain(host, "node.kubernetes.io") {
		return true
	}
	return kubeletAllowedLabels[key]
}

// ValidateNodeMetadata validates node labels and taints. labelsPath and taintsPath are the paths of the fields.
func ValidateNodeMetadata(labelsPath, taintsPath *field.Path, labels map[string]string, taints []NodeTaint) field.ErrorList {
	var errs field.ErrorList
	for k, v := range labels {
		p := labelsPath.Key(k)
		for _, msg := range validation.IsQualifiedName(k) {
			errs = append(errs, field.Invalid(p, k, msg))
		}
		for _, msg := range validation.IsValidLabelValue(v) {
			errs = append(errs, field.Invalid(p, v, msg))
		}
		if !isKubeletLabel(k) {
			errs = append(errs, field.Forbidden(p, "the kubelet is not allowed to register a node with a label of the kubernetes.io or k8s.io namespace "+
				"(use the node.cluster.x-k8s.io/ prefix on the MachineDeployment template labels instead)"))
		}
	}

	seen := map[string]struct{}{}
	for i, t := range taints {
		p := taintsPath.Index(i)
		for _, msg := range validation.IsQualifiedName(t.Key) {
			errs = append(errs, field.Invalid(p.Child("key"), t.Key, msg))
		}
		for _, msg := range validation.IsValidLabelValue(t.Value) {
			errs = append(errs, field.Invalid(p.Child("value"), t.Value, msg))
		}
		switch t.Effect {
		case "NoSchedule", "PreferNoSchedule", "NoExecute":
		default:
			errs = append(errs, field.NotSupported(p.Child("effect"), string(t.Effect), []string{"NoSchedule", "PreferNoSchedule", "NoExecute"}))
		}
		id := t.Key + ":" + string(t.Effect)
		if _, dup := seen[id]; dup {
			errs = append(errs, field.Duplicate(p, id))
		}
		seen[id] = struct{}{}
	}
	return errs
}
