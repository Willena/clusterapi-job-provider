package controller

import (
	"context"
	"errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/finalizers"
	"sigs.k8s.io/cluster-api/util/labels"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
	"github.com/willena/clusterapi-job-provider/internal/pool"
)

// jobMachineOwnedConditions are the condition types the JobMachine controller owns.
var jobMachineOwnedConditions = []string{
	v1alpha1.ReadyCondition,
	clusterv1.PausedCondition,
	v1alpha1.HostClaimedCondition,
	v1alpha1.StateReadyCondition,
	v1alpha1.StepsCompletedCondition,
}

// JobMachineReconciler reconciles a JobMachine object.
type JobMachineReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Steps runs the steps. It defaults to an engine.Runner on Client.
	Steps StepRunner
	// Pool claims and releases hosts. It defaults to a pool.Claimer on Client.
	Pool HostPool
	// APIReader reads hosts without the cache when claiming. It is set from the manager by SetupWithManager and
	// defaults to Client.
	APIReader client.Reader

	// WatchFilterValue restricts the controller to objects with the cluster.x-k8s.io/watch-filter label set to this value.
	WatchFilterValue string
	// MaxConcurrentReconciles defaults to 1.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobmachines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobmachines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobmachines/finalizers,verbs=update
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobhosts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=jobhosts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines;clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *JobMachineReconciler) steps() StepRunner {
	if r.Steps != nil {
		return r.Steps
	}
	return &engine.Runner{Client: r.Client}
}

func (r *JobMachineReconciler) pool() HostPool {
	if r.Pool != nil {
		return r.Pool
	}
	return &pool.Claimer{Client: r.Client, APIReader: r.APIReader}
}

// jmScope carries what one reconcile pass works on.
type jmScope struct {
	jm      *v1alpha1.JobMachine
	machine *clusterv1.Machine // nil when the owner Machine does not exist (only tolerated while deleting)
	cluster *clusterv1.Cluster // nil when the Cluster does not exist (only tolerated while deleting)

	readySet bool
}

func (s *jmScope) setReady(status metav1.ConditionStatus, reason, message string) {
	s.readySet = true
	setCondition(s.jm, v1alpha1.ReadyCondition, status, reason, message)
}

// Reconcile implements the JobMachine contract described in plan section 3.
func (r *JobMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrl.LoggerFrom(ctx)

	jm := &v1alpha1.JobMachine{}
	if err := r.Client.Get(ctx, req.NamespacedName, jm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if r.WatchFilterValue != "" && !labels.HasWatchLabel(jm, r.WatchFilterValue) {
		return ctrl.Result{}, nil
	}

	machine, err := r.getOwnerMachine(ctx, jm)
	if err != nil {
		return ctrl.Result{}, err
	}
	clusterMeta := jm.ObjectMeta
	if machine != nil {
		clusterMeta = machine.ObjectMeta
	}
	cluster, err := getClusterFromMetadata(ctx, r.Client, clusterMeta)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cluster != nil {
		log = log.WithValues("Cluster", klogKey(cluster))
		ctx = ctrl.LoggerInto(ctx, log)
	}

	// The finalizer is only added once both owners exist, so that an orphan never gets stuck.
	if machine != nil && cluster != nil {
		if _, err := finalizers.EnsureFinalizer(ctx, r.Client, jm, v1alpha1.JobMachineFinalizer); err != nil {
			return ctrl.Result{}, err
		}
	}

	// A paused object is not reconciled, deletion included.
	if isPaused, requeue, err := paused.EnsurePausedCondition(ctx, r.Client, cluster, jm); err != nil || isPaused || requeue {
		return ctrl.Result{}, err
	}

	patchHelper, err := patch.NewHelper(jm, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	s := &jmScope{jm: jm, machine: machine, cluster: cluster}
	defer func() {
		r.summarize(s, reterr)
		if err := patchHelper.Patch(ctx, jm, patch.WithOwnedConditions{Conditions: jobMachineOwnedConditions}); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	if !jm.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, s)
	}
	if machine == nil || cluster == nil {
		s.setReady(metav1.ConditionFalse, v1alpha1.WaitingForOwnerReason, "waiting for the owner Machine and Cluster")
		return ctrl.Result{}, nil
	}
	return r.reconcileNormal(ctx, s)
}

// summarize is the final step: Ready is always set. When a pass ended on an error before deciding, the
// current value is kept (a transient API error must not flip a Ready machine) unless it was never set.
func (r *JobMachineReconciler) summarize(s *jmScope, reterr error) {
	if s.readySet {
		return
	}
	if c := findCondition(s.jm.Status.Conditions, v1alpha1.ReadyCondition); c != nil {
		return
	}
	message := "reconciling"
	if reterr != nil {
		message = reterr.Error()
	}
	s.setReady(metav1.ConditionUnknown, v1alpha1.NotReadyReason, message)
}

func (r *JobMachineReconciler) reconcileNormal(ctx context.Context, s *jmScope) (ctrl.Result, error) {
	jm := s.jm

	// The provisioned flag never goes back to false.
	if ptr.Deref(jm.Status.Initialization.Provisioned, false) {
		s.setReady(metav1.ConditionTrue, v1alpha1.ReadyReason, "")
		return ctrl.Result{}, nil
	}

	if !ptr.Deref(s.cluster.Status.Initialization.InfrastructureProvisioned, false) {
		s.setReady(metav1.ConditionFalse, v1alpha1.WaitingForClusterInfrastructureReason, "waiting for the Cluster infrastructure to be provisioned")
		return ctrl.Result{}, nil
	}
	if s.machine.Spec.Bootstrap.DataSecretName == nil || *s.machine.Spec.Bootstrap.DataSecretName == "" {
		s.setReady(metav1.ConditionFalse, v1alpha1.WaitingForBootstrapDataReason, "waiting for the bootstrap data secret")
		return ctrl.Result{}, nil
	}

	if err := validateMachineSpec(&jm.Spec); err != nil {
		s.setReady(metav1.ConditionFalse, v1alpha1.InvalidSpecReason, err.Error())
		return ctrl.Result{}, nil
	}

	var host *v1alpha1.JobHost
	if jm.Spec.HostSelector != nil {
		var noHost bool
		var err error
		host, noHost, err = r.claimHost(ctx, s)
		if err != nil {
			return ctrl.Result{}, err
		}
		if noHost {
			return ctrl.Result{RequeueAfter: noHostRequeueInterval}, nil
		}
	}

	if jm.Spec.State != nil {
		name, err := r.steps().EnsureStatePVC(ctx, jm, engine.StateRequest{Spec: jm.Spec.State, Scheme: r.Scheme})
		if err != nil {
			setCondition(jm, v1alpha1.StateReadyCondition, metav1.ConditionFalse, v1alpha1.StateNotReadyReason, err.Error())
			return ctrl.Result{}, fmt.Errorf("ensuring state PVC: %w", err)
		}
		jm.Status.StatePVC = name
		setCondition(jm, v1alpha1.StateReadyCondition, metav1.ConditionTrue, v1alpha1.StateReadyReason, "")
	}

	if jm.Status.FailureDomain == "" {
		jm.Status.FailureDomain = s.machine.Spec.FailureDomain
	}
	if jm.Spec.ProviderID == "" {
		// Persisted with the first reconcile so that every step sees the same CAPI_PROVIDER_ID.
		jm.Spec.ProviderID = defaultProviderID(jm, s.machine)
	}

	retryValue, retry := retryRequested(jm.Annotations, jm.Status.LastRetry)
	res, err := advanceSteps(ctx, r.steps(), len(jm.Spec.Create),
		func(first bool) engine.Request {
			return r.buildRequest(s, v1alpha1.CreateStage, jm.Spec.Create, host, *s.machine.Spec.Bootstrap.DataSecretName, first && retry)
		},
		func(first bool, res engine.Result) {
			if first && retry {
				jm.Status.LastRetry = retryValue
			}
			applyCreateResult(jm, res)
		})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("running create steps: %w", err)
	}

	switch {
	case res.Failed:
		msg := stepFailureMessage(res)
		setCondition(jm, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.StepFailedReason, msg)
		return ctrl.Result{}, nil
	case res.Done:
		setCondition(jm, v1alpha1.StepsCompletedCondition, metav1.ConditionTrue, v1alpha1.StepsSucceededReason, "")
		// spec.providerID is patched before status.initialization.provisioned by the patch helper.
		if jm.Spec.ProviderID == "" {
			jm.Spec.ProviderID = defaultProviderID(jm, s.machine)
		}
		jm.Status.Initialization.Provisioned = ptr.To(true)
		s.setReady(metav1.ConditionTrue, v1alpha1.ReadyReason, "")
		return ctrl.Result{}, nil
	case res.Running:
		msg := fmt.Sprintf("step %q is running", res.RunningStep)
		setCondition(jm, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.StepRunningReason, msg)
		return ctrl.Result{RequeueAfter: stepRequeueInterval}, nil
	default:
		setCondition(jm, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepsNotStartedReason, "")
		s.setReady(metav1.ConditionFalse, v1alpha1.StepsNotStartedReason, "waiting for the steps to start")
		return ctrl.Result{RequeueAfter: stepRequeueInterval}, nil
	}
}

// claimHost claims (or finds) the JobHost of a pool-mode machine. noHost is true when no host is available.
func (r *JobMachineReconciler) claimHost(ctx context.Context, s *jmScope) (host *v1alpha1.JobHost, noHost bool, err error) {
	jm := s.jm
	host, err = r.pool().Claim(ctx, jm)
	switch {
	case errors.Is(err, pool.ErrNoAvailableHost):
		msg := "no available JobHost matches the hostSelector and resources"
		setCondition(jm, v1alpha1.HostClaimedCondition, metav1.ConditionFalse, v1alpha1.NoAvailableHostReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.NoAvailableHostReason, msg)
		return nil, true, nil
	case err != nil:
		setCondition(jm, v1alpha1.HostClaimedCondition, metav1.ConditionUnknown, v1alpha1.NotReadyReason, err.Error())
		return nil, false, fmt.Errorf("claiming a host: %w", err)
	}
	jm.Status.HostRef = &corev1.LocalObjectReference{Name: host.Name}
	setCondition(jm, v1alpha1.HostClaimedCondition, metav1.ConditionTrue, v1alpha1.HostClaimedReason, "claimed JobHost "+host.Name)
	if len(jm.Status.Addresses) == 0 && len(host.Spec.Addresses) > 0 {
		jm.Status.Addresses = append([]clusterv1.MachineAddress(nil), host.Spec.Addresses...)
	}
	if jm.Status.FailureDomain == "" {
		jm.Status.FailureDomain = host.Spec.FailureDomain
	}
	return host, false, nil
}

// applyCreateResult stores the progress of the create stage on the JobMachine.
func applyCreateResult(jm *v1alpha1.JobMachine, res engine.Result) {
	jm.Status.Steps = res.Statuses
	jm.Status.Outputs = applyOutputs(jm.Status.Outputs, res.Completed)
	for _, c := range res.Completed {
		out := c.Output
		if out.ProviderID != "" {
			jm.Spec.ProviderID = out.ProviderID
		}
		if len(out.Addresses) > 0 {
			jm.Status.Addresses = out.Addresses
		}
		if out.FailureDomain != "" {
			jm.Status.FailureDomain = out.FailureDomain
		}
		jm.Status.Resources = mergeObserved(jm.Status.Resources, out.Resources)
	}
}

// applyDeleteResult stores the progress of the delete stage: only statuses and outputs are tracked.
func applyDeleteResult(jm *v1alpha1.JobMachine, res engine.Result) {
	jm.Status.Steps = res.Statuses
	jm.Status.Outputs = applyOutputs(jm.Status.Outputs, res.Completed)
}

// reconcileDelete runs, in order: cancel create Jobs, mark the host Releasing, run the delete steps,
// release the host, delete the state PVC and remove the finalizer.
//
// In pool mode a failed delete stage quarantines the host (Release with success=false, once: Release is
// idempotent and clears the claim). The machine then stays in Deleting with Ready=False/StepFailed until
// the retry annotation is changed (the steps re-run with the host still resolved from status.hostRef, but
// the host stays Quarantined whatever the outcome) or the finalizer is removed by a human.
func (r *JobMachineReconciler) reconcileDelete(ctx context.Context, s *jmScope) (ctrl.Result, error) {
	jm := s.jm
	if !controllerutil.ContainsFinalizer(jm, v1alpha1.JobMachineFinalizer) {
		return ctrl.Result{}, nil
	}
	runner := r.steps()

	if !ptr.Deref(jm.Status.Initialization.Provisioned, false) && !stepsDone(jm.Spec.Create, v1alpha1.CreateStage, jm.Status.Steps) {
		if err := runner.Cancel(ctx, jm, v1alpha1.CreateStage); err != nil {
			return ctrl.Result{}, fmt.Errorf("cancelling create steps: %w", err)
		}
	}

	isPool := jm.Spec.HostSelector != nil
	var host *v1alpha1.JobHost
	if isPool {
		if err := r.pool().MarkReleasing(ctx, jm); err != nil {
			return ctrl.Result{}, fmt.Errorf("marking the host as releasing: %w", err)
		}
		var err error
		if host, err = r.pool().Get(ctx, jm); err != nil {
			return ctrl.Result{}, err
		}
		if host == nil {
			// Already released or quarantined: keep resolving it so that retried steps still get the host.
			if host, err = hostFromRef(ctx, r.Client, jm.Namespace, jm.Status.HostRef); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// In pool mode with no host ever claimed there is nothing to reset: running a reset step without host
	// would only fail.
	var res engine.Result
	if isPool && host == nil && jm.Status.HostRef == nil {
		res = engine.Result{Done: true, Statuses: jm.Status.Steps}
	} else {
		retryValue, retry := retryRequested(jm.Annotations, jm.Status.LastRetry)
		var err error
		res, err = advanceSteps(ctx, runner, len(jm.Spec.Delete),
			func(first bool) engine.Request {
				// The bootstrap Secret is not mounted: CAPI deletes it together with the Machine, and a pod that mounts
				// a Secret that is gone never starts, which would block the deletion.
				return r.buildRequest(s, v1alpha1.DeleteStage, jm.Spec.Delete, host, "", first && retry)
			},
			func(first bool, res engine.Result) {
				if first && retry {
					jm.Status.LastRetry = retryValue
				}
				applyDeleteResult(jm, res)
			})
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("running delete steps: %w", err)
		}
	}

	switch {
	case res.Failed:
		msg := stepFailureMessage(res)
		setCondition(jm, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepFailedReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.StepFailedReason, "deleting: "+msg)
		if isPool {
			if err := r.pool().Release(ctx, jm, false, msg); err != nil {
				return ctrl.Result{}, fmt.Errorf("quarantining the host: %w", err)
			}
			setCondition(jm, v1alpha1.HostClaimedCondition, metav1.ConditionFalse, v1alpha1.HostQuarantinedReason, "the delete steps failed, the host is quarantined")
		}
		return ctrl.Result{}, nil

	case res.Done:
		if isPool {
			delayedFailure := res.DelayedFailure || stageHasFailedStep(v1alpha1.DeleteStage, jm.Status.Steps)
			msg := ""
			if delayedFailure {
				msg = "a delete step failed (continueOnFailure)"
			}
			if err := r.pool().Release(ctx, jm, !delayedFailure, msg); err != nil {
				return ctrl.Result{}, fmt.Errorf("releasing the host: %w", err)
			}
		}
		if err := runner.DeleteStatePVC(ctx, jm); err != nil {
			return ctrl.Result{}, fmt.Errorf("deleting the state PVC: %w", err)
		}
		controllerutil.RemoveFinalizer(jm, v1alpha1.JobMachineFinalizer)
		s.setReady(metav1.ConditionFalse, v1alpha1.DeletedReason, "deleted")
		return ctrl.Result{}, nil

	default:
		msg := "deleting"
		if res.RunningStep != "" {
			msg = fmt.Sprintf("deleting: step %q is running", res.RunningStep)
		}
		setCondition(jm, v1alpha1.StepsCompletedCondition, metav1.ConditionFalse, v1alpha1.StepRunningReason, msg)
		s.setReady(metav1.ConditionFalse, v1alpha1.DeletingReason, msg)
		return ctrl.Result{RequeueAfter: stepRequeueInterval}, nil
	}
}

// buildRequest builds the engine request of a stage.
func (r *JobMachineReconciler) buildRequest(s *jmScope, stage v1alpha1.StepStage, steps []v1alpha1.Step, host *v1alpha1.JobHost, bootstrapSecret string, retry bool) engine.Request {
	jm := s.jm
	failureDomain := ""
	if s.machine != nil {
		failureDomain = s.machine.Spec.FailureDomain
	}
	if failureDomain == "" && host != nil {
		failureDomain = host.Spec.FailureDomain
	}
	return engine.Request{
		Owner:       jm,
		Scheme:      r.Scheme,
		Stage:       stage,
		Steps:       steps,
		OwnerParams: jm.Spec.Params,
		Identity: engine.Identity{
			ClusterName:   clusterName(s),
			MachineName:   machineName(s),
			Namespace:     jm.Namespace,
			MachineUID:    machineUID(s),
			Role:          machineRole(s.machine),
			ProviderID:    providerIDOf(s),
			FailureDomain: failureDomain,
		},
		Sizing:              engine.Sizing{Flavor: jm.Spec.Flavor, Resources: jm.Spec.Resources},
		NodeLabels:          jm.Spec.NodeLabels,
		NodeTaints:          jm.Spec.NodeTaints,
		Host:                host,
		BootstrapSecretName: bootstrapSecret,
		StatePVCName:        jm.Status.StatePVC,
		Statuses:            jm.Status.Steps,
		Outputs:             jm.Status.Outputs,
		RetryFailed:         retry,
	}
}

func clusterName(s *jmScope) string {
	switch {
	case s.cluster != nil:
		return s.cluster.Name
	case s.machine != nil && s.machine.Labels[clusterv1.ClusterNameLabel] != "":
		return s.machine.Labels[clusterv1.ClusterNameLabel]
	}
	return s.jm.Labels[clusterv1.ClusterNameLabel]
}

// machineName is the name of the owner Machine. It falls back to the owner reference, then to the JobMachine name,
// so that deletion keeps working once the Machine is gone.
func machineName(s *jmScope) string {
	if s.machine != nil {
		return s.machine.Name
	}
	if name, _ := ownerMachineRef(s.jm.ObjectMeta); name != "" {
		return name
	}
	return s.jm.Name
}

func machineUID(s *jmScope) string {
	if s.machine != nil {
		return string(s.machine.UID)
	}
	_, uid := ownerMachineRef(s.jm.ObjectMeta)
	return uid
}

func machineRole(machine *clusterv1.Machine) string {
	if machine != nil {
		if _, ok := machine.Labels[clusterv1.MachineControlPlaneLabel]; ok {
			return "control-plane"
		}
	}
	return "worker"
}

func defaultProviderID(jm *v1alpha1.JobMachine, machine *clusterv1.Machine) string {
	name := jm.Name
	if machine != nil {
		name = machine.Name
	}
	return fmt.Sprintf("job://%s/%s", jm.Namespace, name)
}

func providerIDOf(s *jmScope) string {
	if s.jm.Spec.ProviderID != "" {
		return s.jm.Spec.ProviderID
	}
	return fmt.Sprintf("job://%s/%s", s.jm.Namespace, machineName(s))
}

// validateMachineSpec validates the spec defensively: the webhooks may be disabled.
func validateMachineSpec(spec *v1alpha1.JobMachineSpec) error {
	if spec.HostSelector == nil && spec.Flavor == "" && spec.Resources == nil {
		return errors.New("a dynamic machine (no hostSelector) must set at least one of flavor or resources")
	}
	if spec.HostSelector != nil {
		if _, err := metav1.LabelSelectorAsSelector(spec.HostSelector); err != nil {
			return fmt.Errorf("invalid hostSelector: %w", err)
		}
	}
	if err := validateSizing(spec.Resources); err != nil {
		return err
	}
	if err := validateState(spec.State); err != nil {
		return err
	}
	if errs := v1alpha1.ValidateNodeMetadata(field.NewPath("nodeLabels"), field.NewPath("nodeTaints"), spec.NodeLabels, spec.NodeTaints); len(errs) > 0 {
		return errs.ToAggregate()
	}
	if err := validateSteps("create", spec.Create); err != nil {
		return err
	}
	return validateSteps("delete", spec.Delete)
}

func (r *JobMachineReconciler) getOwnerMachine(ctx context.Context, jm *v1alpha1.JobMachine) (*clusterv1.Machine, error) {
	machine, err := util.GetOwnerMachine(ctx, r.Client, jm.ObjectMeta)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return machine, nil
}

// getClusterFromMetadata returns the Cluster named by the cluster-name label, or nil when there is none.
func getClusterFromMetadata(ctx context.Context, c client.Client, meta metav1.ObjectMeta) (*clusterv1.Cluster, error) {
	cluster, err := util.GetClusterFromMetadata(ctx, c, meta)
	if err != nil {
		if apierrors.IsNotFound(err) || errors.Is(err, util.ErrNoCluster) {
			return nil, nil
		}
		return nil, err
	}
	return cluster, nil
}

func findCondition(conds []metav1.Condition, t string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

func klogKey(o metav1.Object) string { return o.GetNamespace() + "/" + o.GetName() }

// SetupWithManager registers the controller with the manager.
func (r *JobMachineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	log := mgr.GetLogger().WithValues("controller", "jobmachine")
	clusterToJobMachines, err := util.ClusterToTypedObjectsMapper(mgr.GetClient(), &v1alpha1.JobMachineList{}, mgr.GetScheme())
	if err != nil {
		return fmt.Errorf("creating the Cluster to JobMachines mapper: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		// Paused objects are not filtered out: they must reach Reconcile to get their Paused condition.
		For(&v1alpha1.JobMachine{}, builder.WithPredicates(predicates.ResourceHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue))).
		Owns(&batchv1.Job{}).
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(util.MachineToInfrastructureMapFunc(v1alpha1.GroupVersion.WithKind("JobMachine")))).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(clusterToJobMachines),
			builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), log))).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
