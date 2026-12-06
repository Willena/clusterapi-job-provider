// Package engine runs the steps of a JobMachine or JobCluster as Kubernetes Jobs.
//
// It has no CAPI coupling beyond the env and outputs contract described in
// plan/clusterapi-job-provider.md section 5. It never patches the owner object: it creates, reads and
// deletes Jobs and PVCs, and returns the new step statuses for the controller to patch.
package engine

import (
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// Identity is injected into every container as CAPI_* env vars.
type Identity struct {
	ClusterName   string // CAPI_CLUSTER_NAME
	MachineName   string // CAPI_MACHINE_NAME (empty for a JobCluster)
	Namespace     string // CAPI_NAMESPACE
	MachineUID    string // CAPI_MACHINE_UID (empty for a JobCluster)
	Role          string // CAPI_ROLE: "control-plane" or "worker" (empty for a JobCluster)
	ProviderID    string // CAPI_PROVIDER_ID (empty for a JobCluster)
	FailureDomain string // CAPI_FAILURE_DOMAIN
}

// Sizing is what the Jobs get as CAPI_FLAVOR and CAPI_RESOURCES_*. Only set fields are injected.
type Sizing struct {
	Flavor    string
	Resources *v1alpha1.MachineSizing
}

// Request describes the steps to reconcile for one owner and one stage.
type Request struct {
	// Owner is the *v1alpha1.JobMachine or *v1alpha1.JobCluster. Jobs are owned by it
	// (controller reference) and labelled with its name.
	Owner  client.Object
	Scheme *runtime.Scheme

	Stage v1alpha1.StepStage
	Steps []v1alpha1.Step

	// OwnerParams are the owner-level params (spec.params).
	// Precedence: JobTemplate.defaultParams < OwnerParams < step.params.
	OwnerParams map[string]string

	Identity Identity
	Sizing   Sizing

	// NodeLabels and NodeTaints are injected as CAPI_NODE_LABELS and CAPI_NODE_TAINTS. Empty means not set.
	NodeLabels map[string]string
	NodeTaints []v1alpha1.NodeTaint

	// Host is set in pool mode: CAPI_HOST_* env vars are injected and
	// the credentials Secret is mounted at /run/capi/host-credentials.
	Host *v1alpha1.JobHost

	// BootstrapSecretName is mounted read-only at /run/capi/bootstrap (keys value and format). Empty means no mount.
	BootstrapSecretName string

	// StatePVCName is mounted at /run/capi/state. Empty means no mount.
	StatePVCName string

	// Statuses are the current step statuses from the owner status (all stages).
	Statuses []v1alpha1.StepStatus

	// Outputs are the current outputs by step name, injected as CAPI_OUTPUT_<STEP>_<KEY>.
	Outputs map[string]map[string]string

	// RetryFailed resets failed steps of this stage to Pending so a new Job is created.
	RetryFailed bool
}

// StepOutput is the JSON written to the termination message of the output container.
type StepOutput struct {
	ProviderID    string                     `json:"providerID,omitempty"`
	Addresses     []clusterv1.MachineAddress `json:"addresses,omitempty"`
	FailureDomain string                     `json:"failureDomain,omitempty"`
	Resources     *ReportedResources         `json:"resources,omitempty"`
	Outputs       map[string]string          `json:"outputs,omitempty"`

	// JobCluster reserved keys.
	ControlPlaneEndpoint *clusterv1.APIEndpoint    `json:"controlPlaneEndpoint,omitempty"`
	FailureDomains       []clusterv1.FailureDomain `json:"failureDomains,omitempty"`
}

// ReportedResources is the observed size, as quantity strings.
type ReportedResources struct {
	CPU    *resource.Quantity `json:"cpu,omitempty"`
	Memory *resource.Quantity `json:"memory,omitempty"`
	Disk   *resource.Quantity `json:"disk,omitempty"`
}

// CompletedStep is a step that succeeded during this reconcile, with its parsed output.
type CompletedStep struct {
	Name   string
	Output StepOutput
}

// Result is the outcome of one Reconcile call.
type Result struct {
	// Statuses are the new statuses for ALL stages (statuses of other stages are carried over unchanged).
	Statuses []v1alpha1.StepStatus

	// Completed lists steps that went to Succeeded in this call, in order. The controller applies their
	// outputs (status.outputs[step] = Output.Outputs, providerID, addresses, ...) and patches the owner.
	Completed []CompletedStep

	// Done is true when every step of the stage is finished (all Succeeded, or Failed with continueOnFailure).
	// It is also true for an empty step list.
	Done bool

	// Failed is true when a step failed and the stage cannot proceed. FailedStep, FailedJob, FailedPod and
	// Message describe it. There are no terminal failures: the controller maps this to Ready=False reason=StepFailed.
	Failed     bool
	FailedStep string
	FailedJob  string
	FailedPod  string
	Message    string

	// Running is true when a Job was created or is still running; the controller should rely on Job watches
	// (Jobs are owned by the owner) and optionally requeue.
	Running     bool
	RunningStep string

	// DelayedFailure is true in the delete stage when a step with continueOnFailure failed but the stage went on.
	// The controller uses this to quarantine a pool host.
	DelayedFailure bool
}

// StateRequest is the input of EnsureStatePVC.
type StateRequest struct {
	Spec   *v1alpha1.StateSpec
	Scheme *runtime.Scheme
}
