package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// JobHostReconciler keeps the phase of JobHosts consistent. Claims and releases are done by the JobMachine
// controller through the pool; this controller only defaults the phase and quarantines stale claims.
type JobHostReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader is used to double-check that a claiming JobMachine is really gone before a host is
	// quarantined. It defaults to Client.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobhosts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobhosts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobmachines,verbs=get;list;watch

// Reconcile implements reconcile.Reconciler.
func (r *JobHostReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	host := &v1alpha1.JobHost{}
	if err := r.Get(ctx, req.NamespacedName, host); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	switch host.Status.Phase {
	case "":
		host.Status.Phase = v1alpha1.HostAvailable
		return ctrl.Result{}, ignoreConflictNotFound(r.Status().Update(ctx, host))

	case v1alpha1.HostClaimed, v1alpha1.HostReleasing:
		stale, err := r.claimIsStale(ctx, host)
		if err != nil || !stale {
			return ctrl.Result{}, err
		}
		name := "<unset>"
		if host.Status.ClaimRef != nil {
			name = host.Status.ClaimRef.Name
		}
		log.FromContext(ctx).Info("Quarantining JobHost: claiming JobMachine disappeared", "jobMachine", name)
		host.Status.Phase = v1alpha1.HostQuarantined
		host.Status.Message = fmt.Sprintf("claiming JobMachine %s disappeared; manual cleanup required", name)
		return ctrl.Result{}, ignoreConflictNotFound(r.Status().Update(ctx, host))
	}

	// Available and Quarantined hosts are left alone.
	return ctrl.Result{}, nil
}

// claimIsStale reports whether the JobMachine referenced by the claim is gone or is another object.
func (r *JobHostReconciler) claimIsStale(ctx context.Context, host *v1alpha1.JobHost) (bool, error) {
	ref := host.Status.ClaimRef
	if ref == nil {
		return true, nil
	}
	key := client.ObjectKey{Namespace: host.Namespace, Name: ref.Name}
	m := &v1alpha1.JobMachine{}
	err := r.Get(ctx, key, m)
	if apierrors.IsNotFound(err) && r.APIReader != nil {
		// The cache may lag behind: confirm with the API server before quarantining.
		err = r.APIReader.Get(ctx, key, m)
	}
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("getting JobMachine %s: %w", ref.Name, err)
	}
	return m.UID != ref.UID, nil
}

func ignoreConflictNotFound(err error) error {
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		// The host changed under us: a new event triggers another reconcile.
		return nil
	}
	return err
}

// jobMachineToJobHosts maps a JobMachine to the hosts whose claimRef points to it.
func (r *JobHostReconciler) jobMachineToJobHosts(ctx context.Context, obj client.Object) []reconcile.Request {
	var hosts v1alpha1.JobHostList
	if err := r.List(ctx, &hosts, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing JobHosts")
		return nil
	}
	var reqs []reconcile.Request
	for i := range hosts.Items {
		h := &hosts.Items[i]
		if h.Status.ClaimRef != nil && h.Status.ClaimRef.Name == obj.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(h)})
		}
	}
	return reqs
}

// SetupWithManager registers the controller with the manager.
func (r *JobHostReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("jobhost").
		For(&v1alpha1.JobHost{}).
		Watches(&v1alpha1.JobMachine{}, handler.EnqueueRequestsFromMapFunc(r.jobMachineToJobHosts)).
		Complete(r)
}
