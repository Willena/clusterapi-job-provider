package controller

import (
	"context"
	"errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/finalizers"
	"sigs.k8s.io/cluster-api/util/labels"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
)

// jobClusterOwnedConditions are the condition types the JobCluster controller owns.
var jobClusterOwnedConditions = []string{
	v1alpha1.ReadyCondition,
	clusterv1.PausedCondition,
	v1alpha1.StateReadyCondition,
	v1alpha1.StepsCompletedCondition,
}

// JobClusterReconciler reconciles a JobCluster object.
type JobClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Steps runs the steps. It defaults to an engine.Runner on Client.
	Steps StepRunner

	// WatchFilterValue restricts the controller to objects with the cluster.x-k8s.io/watch-filter label set to this value.
	WatchFilterValue string
	// MaxConcurrentReconciles defaults to 1.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *JobClusterReconciler) steps() StepRunner {
	if r.Steps != nil {
		return r.Steps
	}
	return &engine.Runner{Client: r.Client}
}

type jcScope struct {
	jc      *v1alpha1.JobCluster
	cluster *clusterv1.Cluster // nil while the Cluster did not set its owner reference

	readySet bool
}

func (s *jcScope) setReady(status metav1.ConditionStatus, reason, message string) {
	s.readySet = true
	setCondition(s.jc, v1alpha1.ReadyCondition, status, reason, message)
}

// Reconcile implements the infrastructure cluster contract for JobCluster.
func (r *JobClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	jc := &v1alpha1.JobCluster{}
	if err := r.Client.Get(ctx, req.NamespacedName, jc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if r.WatchFilterValue != "" && !labels.HasWatchLabel(jc, r.WatchFilterValue) {
		return ctrl.Result{}, nil
	}
	if annotations.IsExternallyManaged(jc) {
		ctrl.LoggerFrom(ctx).V(4).Info("JobCluster is externally managed, skipping")
		return ctrl.Result{}, nil
	}

	cluster, err := util.GetOwnerCluster(ctx, r.Client, jc.ObjectMeta)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if apierrors.IsNotFound(err) {
		cluster = nil
	}

	if cluster != nil {
		if _, err := finalizers.EnsureFinalizer(ctx, r.Client, jc, v1alpha1.JobClusterFinalizer); err != nil {
			return ctrl.Result{}, err
		}
	}

	// A paused object is not reconciled, deletion included.
	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, r.Client, cluster, jc); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	patchHelper, err := patch.NewHelper(jc, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	s := &jcScope{jc: jc, cluster: cluster}
	defer func() {
		if !s.readySet && findCondition(jc.Status.Conditions, v1alpha1.ReadyCondition) == nil {
			s.setReady(metav1.ConditionUnknown, v1alpha1.NotReadyReason, "reconciling")
		}
		if err := patchHelper.Patch(ctx, jc, patch.WithOwnedConditions{Conditions: jobClusterOwnedConditions}); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	if !jc.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, s)
	}
	if cluster == nil {
		s.setReady(metav1.ConditionFalse, v1alpha1.WaitingForOwnerReason, "waiting for the Cluster to set its owner reference")
		return ctrl.Result{}, nil
	}
	return r.reconcileNormal(ctx, s)
}

func (r *JobClusterReconciler) reconcileNormal(ctx context.Context, s *jcScope) (ctrl.Result, error) {
	jc := s.jc

	if len(jc.Status.FailureDomains) == 0 && len(jc.Spec.FailureDomains) > 0 {
		jc.Status.FailureDomains = append([]clusterv1.FailureDomain(nil), jc.Spec.FailureDomains...)
	}

	// The provisioned flag never goes back to false.
	if ptr.Deref(jc.Status.Initialization.Provisioned, false) {
		s.setReady(metav1.ConditionTrue, v1alpha1.ReadyReason, "")
		return ctrl.Result{}, nil
	}

	if err := validateClusterSpec(&jc.Spec); err != nil {
		s.setReady(metav1.ConditionFalse, v1alpha1.InvalidSpecReason, err.Error())
		return ctrl.Result{}, nil
	}

	runner := r.steps()
	if jc.Spec.State != nil {
		name, err := runner.EnsureStatePVC(ctx, jc, engine.StateRequest{Spec: jc.Spec.State, Scheme: r.Scheme})
		if err != nil {
			setCondition(jc, v1alpha1.StateReadyCondition, metav1.ConditionFalse, v1alpha1.StateNotReadyReason, err.Error())
			return ctrl.Result{}, fmt.Errorf("ensuring state PVC: %w", err)
		}
		jc.Status.StatePVC = name
		setCondition(jc, v1alpha1.StateReadyCondition, metav1.ConditionTrue, v1alpha1.StateReadyReason, "")
	}

	retryValue, retry := retryRequested(jc.Annotations, jc.Status.LastRetry)
	res, err := advanceSteps(ctx, runner, len(jc.Spec.Create),
		func(first bool) engine.Request {
			return r.buildRequest(s, v1alpha1.CreateStage, jc.Spec.Create, first && retry)
		},
		func(first bool, res engine.Result) {
			if first && retry {
				jc.Status.LastRetry = retryValue
			}
			applyClusterCreateResult(jc, res)
		})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("running create steps: %w", err)
	}

	switch {
	case res.Failed:
		msg := stepFailureMessage(res)
		setCondition(jc, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.StepFailedReason, msg)
		return ctrl.Result{}, nil
	case res.Done:
		// The control plane endpoint is not awaited: it may come from the Cluster instead.
		setCondition(jc, v1alpha1.StepsCompletedCondition, metav1.ConditionTrue, v1alpha1.StepsSucceededReason, "")
		jc.Status.Initialization.Provisioned = ptr.To(true)
		s.setReady(metav1.ConditionTrue, v1alpha1.ReadyReason, "")
		return ctrl.Result{}, nil
	case res.Running:
		msg := fmt.Sprintf("step %q is running", res.RunningStep)
		setCondition(jc, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.StepRunningReason, msg)
		return ctrl.Result{RequeueAfter: stepRequeueInterval}, nil
	default:
		setCondition(jc, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepsNotStartedReason, "")
		s.setReady(metav1.ConditionFalse, v1alpha1.StepsNotStartedReason, "waiting for the steps to start")
		return ctrl.Result{RequeueAfter: stepRequeueInterval}, nil
	}
}

// applyClusterCreateResult stores the progress of the create stage and the reserved outputs.
// The endpoint from a step only fills spec.controlPlaneEndpoint when the user did not set it.
func applyClusterCreateResult(jc *v1alpha1.JobCluster, res engine.Result) {
	jc.Status.Steps = res.Statuses
	jc.Status.Outputs = applyOutputs(jc.Status.Outputs, res.Completed)
	for _, c := range res.Completed {
		if ep := c.Output.ControlPlaneEndpoint; ep != nil && ep.IsValid() && jc.Spec.ControlPlaneEndpoint.IsZero() {
			jc.Spec.ControlPlaneEndpoint = *ep
		}
		if len(c.Output.FailureDomains) > 0 {
			jc.Status.FailureDomains = c.Output.FailureDomains
		}
	}
}

// reconcileDelete cancels the unfinished create Jobs, runs the delete steps, deletes the state PVC and
// removes the finalizer. A failed delete step keeps the object in Deleting with Ready=False/StepFailed until
// the retry annotation is changed.
func (r *JobClusterReconciler) reconcileDelete(ctx context.Context, s *jcScope) (ctrl.Result, error) {
	jc := s.jc
	if !controllerutil.ContainsFinalizer(jc, v1alpha1.JobClusterFinalizer) {
		return ctrl.Result{}, nil
	}
	runner := r.steps()

	if !ptr.Deref(jc.Status.Initialization.Provisioned, false) && !stepsDone(jc.Spec.Create, v1alpha1.CreateStage, jc.Status.Steps) {
		if err := runner.Cancel(ctx, jc, v1alpha1.CreateStage); err != nil {
			return ctrl.Result{}, fmt.Errorf("cancelling create steps: %w", err)
		}
	}

	retryValue, retry := retryRequested(jc.Annotations, jc.Status.LastRetry)
	res, err := advanceSteps(ctx, runner, len(jc.Spec.Delete),
		func(first bool) engine.Request {
			return r.buildRequest(s, v1alpha1.DeleteStage, jc.Spec.Delete, first && retry)
		},
		func(first bool, res engine.Result) {
			if first && retry {
				jc.Status.LastRetry = retryValue
			}
			jc.Status.Steps = res.Statuses
			jc.Status.Outputs = applyOutputs(jc.Status.Outputs, res.Completed)
		})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("running delete steps: %w", err)
	}

	switch {
	case res.Failed:
		msg := stepFailureMessage(res)
		setCondition(jc, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.StepFailedReason, "deleting: "+msg)
		return ctrl.Result{}, nil
	case res.Done:
		if err := runner.DeleteStatePVC(ctx, jc); err != nil {
			return ctrl.Result{}, fmt.Errorf("deleting the state PVC: %w", err)
		}
		controllerutil.RemoveFinalizer(jc, v1alpha1.JobClusterFinalizer)
		s.setReady(metav1.ConditionFalse, v1alpha1.DeletedReason, "deleted")
		return ctrl.Result{}, nil
	default:
		msg := "deleting"
		if res.RunningStep != "" {
			msg = fmt.Sprintf("deleting: step %q is running", res.RunningStep)
		}
		setCondition(jc, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.DeletingReason, msg)
		return ctrl.Result{RequeueAfter: stepRequeueInterval}, nil
	}
}

// buildRequest builds the engine request of a stage. A JobCluster has no machine identity, bootstrap, host or sizing.
func (r *JobClusterReconciler) buildRequest(s *jcScope, stage v1alpha1.StepStage, steps []v1alpha1.Step, retry bool) engine.Request {
	jc := s.jc
	name := jc.Name
	if s.cluster != nil {
		name = s.cluster.Name
	} else if n := jc.Labels[clusterv1.ClusterNameLabel]; n != "" {
		name = n
	}
	return engine.Request{
		Owner:        jc,
		Scheme:       r.Scheme,
		Stage:        stage,
		Steps:        steps,
		OwnerParams:  jc.Spec.Params,
		Identity:     engine.Identity{ClusterName: name, Namespace: jc.Namespace},
		StatePVCName: jc.Status.StatePVC,
		Statuses:     jc.Status.Steps,
		Outputs:      jc.Status.Outputs,
		RetryFailed:  retry,
	}
}

// validateClusterSpec validates the spec defensively: the webhooks may be disabled.
func validateClusterSpec(spec *v1alpha1.JobClusterSpec) error {
	if err := validateState(spec.State); err != nil {
		return err
	}
	if err := validateSteps("create", spec.Create); err != nil {
		return err
	}
	if err := validateSteps("delete", spec.Delete); err != nil {
		return err
	}
	if spec.ControlPlaneEndpoint.Host == "" && spec.ControlPlaneEndpoint.Port != 0 {
		return errors.New("controlPlaneEndpoint.host is required when the port is set")
	}
	return nil
}

// SetupWithManager registers the controller with the manager.
func (r *JobClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	log := mgr.GetLogger().WithValues("controller", "jobcluster")
	return ctrl.NewControllerManagedBy(mgr).
		// Paused objects are not filtered out: they must reach Reconcile to get their Paused condition.
		For(&v1alpha1.JobCluster{}, builder.WithPredicates(
			predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue),
			predicates.ResourceIsNotExternallyManaged(mgr.GetScheme(), log),
		)).
		Owns(&batchv1.Job{}).
		Watches(&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(util.ClusterToInfrastructureMapFunc(context.Background(), v1alpha1.GroupVersion.WithKind("JobCluster"), mgr.GetClient(), &v1alpha1.JobCluster{})),
			builder.WithPredicates(predicates.ClusterPausedTransitions(mgr.GetScheme(), log))).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
