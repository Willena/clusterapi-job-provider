package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/annotations"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// Annotations of the cluster-autoscaler clusterapi provider. The capacity annotations override what it reads from
// the scalable resource, and are the only way to give it node labels and taints from the infrastructure side.
const (
	autoscalerMinSizeAnnotation = "cluster.x-k8s.io/cluster-api-autoscaler-node-group-min-size"
	autoscalerMaxSizeAnnotation = "cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size"
	autoscalerLabelsAnnotation  = "capacity.cluster-autoscaler.kubernetes.io/labels"
	autoscalerTaintsAnnotation  = "capacity.cluster-autoscaler.kubernetes.io/taints"
)

// nodePropagatedLabelDomains are the domains whose MachineDeployment template labels Cluster API propagates to the Node.
var nodePropagatedLabelDomains = []string{"node-role.kubernetes.io", "node-restriction.kubernetes.io", "node.cluster.x-k8s.io"}

// syncNodeMetadata mirrors the node labels and taints of the template into the cluster-autoscaler capacity
// annotations of the autoscaled MachineDeployments that reference it. Only the annotations are written, never the
// MachineDeployment template, so no rollout is triggered.
//
// Priority, highest first:
//  1. a capacity annotation set by hand (never touched);
//  2. the labels (node.cluster.x-k8s.io/ prefix and the like) and taints of the MachineDeployment template;
//  3. the nodeLabels and nodeTaints of the JobMachineTemplate.
//
// The annotation holds the effective result, since the autoscaler does not see the infrastructure template.
func (r *JobMachineTemplateReconciler) syncNodeMetadata(ctx context.Context, tpl *v1alpha1.JobMachineTemplate) error {
	list := &clusterv1.MachineDeploymentList{}
	if err := r.Client.List(ctx, list, client.InNamespace(tpl.Namespace)); err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		md := &list.Items[i]
		if !referencesTemplate(md, tpl) || !md.DeletionTimestamp.IsZero() || annotations.HasPaused(md) || !isAutoscaled(md) {
			continue
		}
		labels := effectiveNodeLabels(tpl.Spec.Template.Spec.NodeLabels, md)
		taints := effectiveNodeTaints(tpl.Spec.Template.Spec.NodeTaints, md)
		out := syncAnnotations(md.Annotations, v1alpha1.FormatNodeLabels(labels), v1alpha1.FormatNodeTaints(taints))
		if maps.Equal(md.Annotations, out) {
			continue
		}
		base := md.DeepCopy()
		md.Annotations = out
		if err := r.Client.Patch(ctx, md, client.MergeFrom(base)); err != nil {
			errs = append(errs, err)
		}
	}
	return kerrors.NewAggregate(errs)
}

// templateForMachineDeployment maps a MachineDeployment to the JobMachineTemplate it references.
func templateForMachineDeployment(_ context.Context, obj client.Object) []reconcile.Request {
	md, ok := obj.(*clusterv1.MachineDeployment)
	if !ok {
		return nil
	}
	ref := md.Spec.Template.Spec.InfrastructureRef
	if ref.Kind != "JobMachineTemplate" || ref.APIGroup != v1alpha1.GroupVersion.Group {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: md.Namespace, Name: ref.Name}}}
}

func referencesTemplate(md *clusterv1.MachineDeployment, tpl *v1alpha1.JobMachineTemplate) bool {
	ref := md.Spec.Template.Spec.InfrastructureRef
	return ref.Kind == "JobMachineTemplate" && ref.APIGroup == v1alpha1.GroupVersion.Group && ref.Name == tpl.Name
}

// isAutoscaled reports whether the autoscaler manages the MachineDeployment: it needs both size annotations.
func isAutoscaled(md *clusterv1.MachineDeployment) bool {
	_, hasMin := md.Annotations[autoscalerMinSizeAnnotation]
	_, hasMax := md.Annotations[autoscalerMaxSizeAnnotation]
	return hasMin && hasMax
}

func isNodePropagatedLabel(key string) bool {
	host, _, found := strings.Cut(key, "/")
	if !found {
		return false
	}
	for _, d := range nodePropagatedLabelDomains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// effectiveNodeLabels returns the template labels overlaid with the labels the MachineDeployment propagates to the
// Node. It is empty when the template has no labels: nothing is then managed.
func effectiveNodeLabels(tplLabels map[string]string, md *clusterv1.MachineDeployment) map[string]string {
	if len(tplLabels) == 0 {
		return nil
	}
	out := maps.Clone(tplLabels)
	for k, v := range md.Spec.Template.Labels {
		if isNodePropagatedLabel(k) {
			out[k] = v
		}
	}
	return out
}

// effectiveNodeTaints returns the template taints overlaid with the taints of the MachineDeployment template, which
// win on the same key and effect. It is empty when the template has no taints: nothing is then managed.
func effectiveNodeTaints(tplTaints []v1alpha1.NodeTaint, md *clusterv1.MachineDeployment) []v1alpha1.NodeTaint {
	if len(tplTaints) == 0 {
		return nil
	}
	out := append([]v1alpha1.NodeTaint(nil), tplTaints...)
	for _, mt := range md.Spec.Template.Spec.Taints {
		taint := v1alpha1.NodeTaint{Key: mt.Key, Value: mt.Value, Effect: mt.Effect}
		replaced := false
		for i := range out {
			if out[i].Key == taint.Key && out[i].Effect == taint.Effect {
				out[i] = taint
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, taint)
		}
	}
	return out
}

func hashValue(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:4])
}

func parseSyncMarker(v string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(v, ",") {
		if name, hash, ok := strings.Cut(part, "="); ok && name != "" {
			out[name] = hash
		}
	}
	return out
}

func formatSyncMarker(m map[string]string) string {
	parts := make([]string, 0, len(m))
	for name, hash := range m {
		parts = append(parts, name+"="+hash)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// syncAnnotations returns the annotations with the autoscaler labels and taints annotations set to the given values
// (an empty value removes the annotation). A field is only written when it is absent or was written by this
// function and not edited since; a value set by hand is left alone and no longer tracked.
func syncAnnotations(in map[string]string, labels, taints string) map[string]string {
	out := maps.Clone(in)
	if out == nil {
		out = map[string]string{}
	}
	marker := parseSyncMarker(in[v1alpha1.NodeMetadataSyncAnnotation])

	for _, f := range []struct{ name, annotation, value string }{
		{"labels", autoscalerLabelsAnnotation, labels},
		{"taints", autoscalerTaintsAnnotation, taints},
	} {
		current, has := out[f.annotation]
		recorded, managed := marker[f.name]
		if has && (!managed || hashValue(current) != recorded) {
			delete(marker, f.name)
			continue
		}
		if f.value == "" {
			delete(out, f.annotation)
			delete(marker, f.name)
			continue
		}
		out[f.annotation] = f.value
		marker[f.name] = hashValue(f.value)
	}

	if len(marker) == 0 {
		delete(out, v1alpha1.NodeMetadataSyncAnnotation)
	} else {
		out[v1alpha1.NodeMetadataSyncAnnotation] = formatSyncMarker(marker)
	}
	return out
}
