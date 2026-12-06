package v1alpha1

// Condition types shared by the Job* kinds.
const (
	// ReadyCondition summarizes the whole lifecycle of an object, deletion included.
	ReadyCondition = "Ready"

	// StepsCompletedCondition reports the progress of the create (or delete) steps.
	StepsCompletedCondition = "StepsCompleted"

	// HostClaimedCondition reports whether a JobHost was claimed (pool mode only).
	HostClaimedCondition = "HostClaimed"

	// StateReadyCondition reports whether the per-machine state PVC exists.
	StateReadyCondition = "StateReady"
)

// Reasons used on conditions.
const (
	// ReadyReason is used when a condition is true.
	ReadyReason = "Ready"

	// NotReadyReason is a generic false reason.
	NotReadyReason = "NotReady"

	// WaitingForClusterInfrastructureReason: Cluster.status.initialization.infrastructureProvisioned is not true yet.
	WaitingForClusterInfrastructureReason = "WaitingForClusterInfrastructure"

	// WaitingForBootstrapDataReason: Machine.spec.bootstrap.dataSecretName is not set yet.
	WaitingForBootstrapDataReason = "WaitingForBootstrapData"

	// WaitingForOwnerReason: the owning Machine or Cluster was not found yet.
	WaitingForOwnerReason = "WaitingForOwner"

	// StepRunningReason: a step Job is running.
	StepRunningReason = "StepRunning"

	// StepFailedReason: a step Job failed. There are no terminal failures in v1beta2; the condition carries the details.
	StepFailedReason = "StepFailed"

	// StepsSucceededReason: all steps succeeded.
	StepsSucceededReason = "StepsSucceeded"

	// StepsNotStartedReason: steps have not been started.
	StepsNotStartedReason = "StepsNotStarted"

	// InvalidSpecReason: the spec is invalid.
	InvalidSpecReason = "InvalidSpec"

	// NoAvailableHostReason: no JobHost matches in pool mode.
	NoAvailableHostReason = "NoAvailableHost"

	// HostClaimedReason: a JobHost is claimed.
	HostClaimedReason = "HostClaimed"

	// StateNotReadyReason: the state PVC was not created or found.
	StateNotReadyReason = "StateNotReady"

	// StateReadyReason: the state PVC exists.
	StateReadyReason = "StateReady"

	// NotRequiredReason: the feature is not configured on this object.
	NotRequiredReason = "NotRequired"

	// DeletingReason: the object is being deleted.
	DeletingReason = "Deleting"

	// DeletedReason: deletion finished.
	DeletedReason = "Deleted"

	// HostQuarantinedReason: the delete steps failed and the host is quarantined.
	HostQuarantinedReason = "HostQuarantined"
)

const (
	// JobMachineFinalizer allows the controller to run the delete steps before removing the JobMachine.
	JobMachineFinalizer = "jobmachine.infrastructure.cluster.x-k8s.io"

	// JobClusterFinalizer allows the controller to run the delete steps before removing the JobCluster.
	JobClusterFinalizer = "jobcluster.infrastructure.cluster.x-k8s.io"

	// JobHostFinalizer protects a claimed JobHost from deletion.
	JobHostFinalizer = "jobhost.infrastructure.cluster.x-k8s.io"
)

const (
	// RetryAnnotation, when set to any new value on a JobMachine or JobCluster, resets failed steps so they are retried.
	RetryAnnotation = "infrastructure.cluster.x-k8s.io/retry"

	// NodeMetadataSyncAnnotation is set by the controller on a MachineDeployment whose cluster-autoscaler
	// labels or taints annotation it manages. Its value is "labels=<hash>,taints=<hash>", the hash of the value written.
	// An annotation edited afterwards (hash mismatch) is treated as owned by the user and is never touched again.
	NodeMetadataSyncAnnotation = "capj.cluster.x-k8s.io/node-metadata-sync"

	// MachineNameLabel and the other labels are set on step Jobs and the state PVC.
	MachineNameLabel = "infrastructure.cluster.x-k8s.io/job-machine-name"
	// ClusterObjectNameLabel is set on the Jobs created for a JobCluster.
	ClusterObjectNameLabel = "infrastructure.cluster.x-k8s.io/job-cluster-name"
	// StageLabel is "create" or "delete" on step Jobs.
	StageLabel = "infrastructure.cluster.x-k8s.io/step-stage"
	// StepLabel is the step name on step Jobs.
	StepLabel = "infrastructure.cluster.x-k8s.io/step-name"
)
