package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/labels"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// JobMachineTemplateReconciler keeps status.capacity and status.nodeInfo of a JobMachineTemplate in sync
// with spec.template.spec.resources, which lets cluster-autoscaler scale a MachineDeployment from zero.
// It also mirrors nodeLabels and nodeTaints into the autoscaler annotations of the MachineDeployments that use it.
type JobMachineTemplateReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// WatchFilterValue restricts the controller to objects with the cluster.x-k8s.io/watch-filter label set to this value.
	WatchFilterValue string
	// MaxConcurrentReconciles defaults to 1.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobmachinetemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobmachinetemplates/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machinedeployments,verbs=get;list;watch;patch

// Reconcile derives the capacity and node info of the template.
func (r *JobMachineTemplateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	tpl := &v1alpha1.JobMachineTemplate{}
	if err := r.Client.Get(ctx, req.NamespacedName, tpl); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if r.WatchFilterValue != "" && !labels.HasWatchLabel(tpl, r.WatchFilterValue) {
		return ctrl.Result{}, nil
	}
	if !tpl.DeletionTimestamp.IsZero() || annotations.HasPaused(tpl) {
		return ctrl.Result{}, nil
	}

	patchHelper, err := patch.NewHelper(tpl, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	capacity, nodeInfo := templateCapacity(tpl.Spec.Template.Spec.Resources)
	if !apiequality.Semantic.DeepEqual(tpl.Status.Capacity, capacity) {
		tpl.Status.Capacity = capacity
	}
	if !apiequality.Semantic.DeepEqual(tpl.Status.NodeInfo, nodeInfo) {
		tpl.Status.NodeInfo = nodeInfo
	}

	if err := patchHelper.Patch(ctx, tpl); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.syncNodeMetadata(ctx, tpl)
}

// templateCapacity derives the capacity and node info from the explicit sizing. Only what is known is set:
// with a flavor only (no resources) both are empty.
func templateCapacity(res *v1alpha1.MachineSizing) (corev1.ResourceList, *v1alpha1.NodeInfo) {
	if res == nil {
		return nil, nil
	}
	var capacity corev1.ResourceList
	add := func(name corev1.ResourceName, q *resource.Quantity) {
		if q == nil {
			return
		}
		if capacity == nil {
			capacity = corev1.ResourceList{}
		}
		capacity[name] = q.DeepCopy()
	}
	add(corev1.ResourceCPU, res.CPU)
	add(corev1.ResourceMemory, res.Memory)
	add(corev1.ResourceEphemeralStorage, res.Disk)

	var nodeInfo *v1alpha1.NodeInfo
	if res.NodeInfo != nil && (res.NodeInfo.Architecture != "" || res.NodeInfo.OperatingSystem != "") {
		nodeInfo = res.NodeInfo.DeepCopy()
	}
	return capacity, nodeInfo
}

// SetupWithManager registers the controller with the manager.
func (r *JobMachineTemplateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	log := mgr.GetLogger().WithValues("controller", "jobmachinetemplate")
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.JobMachineTemplate{}, builder.WithPredicates(predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue))).
		Watches(&clusterv1.MachineDeployment{}, handler.EnqueueRequestsFromMapFunc(templateForMachineDeployment)).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
