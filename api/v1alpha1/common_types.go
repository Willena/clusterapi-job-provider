package v1alpha1

import (
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Step is one Kubernetes Job run at a given point of the lifecycle.
// Exactly one of templateRef and job must be set.
// +kubebuilder:validation:XValidation:rule="has(self.templateRef) != has(self.job)",message="exactly one of templateRef and job must be set"
type Step struct {
	// name identifies the step. It is used in Job names and in output variable names.
	// +required
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=40
	Name string `json:"name"`

	// templateRef references a reusable JobTemplate in the same namespace.
	// +optional
	TemplateRef *corev1.LocalObjectReference `json:"templateRef,omitempty"`

	// job is an inline Job definition.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	Job *batchv1.JobTemplateSpec `json:"job,omitempty"`

	// params are step-level parameters. They have the highest precedence:
	// JobTemplate.defaultParams < owner params < step params.
	// +optional
	Params map[string]string `json:"params,omitempty"`

	// timeout maps to the Job activeDeadlineSeconds.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// outputContainer is the container whose termination message holds the step output. Defaults to the first container.
	// +optional
	OutputContainer string `json:"outputContainer,omitempty"`

	// continueOnFailure only applies to delete steps: when true, a failure does not stop the following steps.
	// +optional
	ContinueOnFailure bool `json:"continueOnFailure,omitempty"`
}

// StateSpec requests a small per-owner PVC mounted at /run/capi/state in every step.
type StateSpec struct {
	// size of the PVC.
	// +required
	Size resource.Quantity `json:"size"`

	// storageClassName of the PVC. The default StorageClass is used when unset.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`
}

// MachineSizing describes the explicit size of a machine.
// The controller does not interpret sizes: it validates, normalizes and hands them to the Jobs.
type MachineSizing struct {
	// cpu is the vCPU count. It must be a positive whole number.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// memory, for example 8Gi.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`

	// disk is the root disk size, for example 80Gi.
	// +optional
	Disk *resource.Quantity `json:"disk,omitempty"`

	// extraDisks are additional disks, for example a dedicated etcd data disk.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	ExtraDisks []DiskSpec `json:"extraDisks,omitempty"`

	// nodeInfo describes the architecture and OS of the machine. It is used to autoscale from zero.
	// +optional
	NodeInfo *NodeInfo `json:"nodeInfo,omitempty"`
}

// NodeTaint is a taint the kubelet registers the Node with.
type NodeTaint struct {
	// key of the taint, a qualified name.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=317
	Key string `json:"key"`

	// value of the taint, a label value.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Value string `json:"value,omitempty"`

	// effect of the taint.
	// +required
	// +kubebuilder:validation:Enum=NoSchedule;PreferNoSchedule;NoExecute
	Effect corev1.TaintEffect `json:"effect"`
}

// DiskSpec describes an additional disk.
type DiskSpec struct {
	// name of the disk.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// size of the disk.
	// +required
	Size resource.Quantity `json:"size"`

	// params are free-form parameters, for example datastore or tier, interpreted by the recipe.
	// +optional
	Params map[string]string `json:"params,omitempty"`
}

// NodeInfo describes the architecture and operating system of a node.
type NodeInfo struct {
	// architecture of the node.
	// +optional
	// +kubebuilder:validation:Enum=amd64;arm64;s390x;ppc64le
	Architecture string `json:"architecture,omitempty"`

	// operatingSystem of the node.
	// +optional
	// +kubebuilder:validation:Enum=linux;windows
	OperatingSystem string `json:"operatingSystem,omitempty"`
}

// ObservedResources is the size reported by a step, which may differ from the requested size
// (for example when CloudBolt rounds to its own tiers).
type ObservedResources struct {
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// +optional
	Disk *resource.Quantity `json:"disk,omitempty"`
}

// StepStage is the phase of the lifecycle a step belongs to.
type StepStage string

const (
	// CreateStage steps run while the owner is created.
	CreateStage StepStage = "create"
	// DeleteStage steps run while the owner is deleted.
	DeleteStage StepStage = "delete"
)

// StepPhase is the state of a step.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type StepPhase string

const (
	StepPending   StepPhase = "Pending"
	StepRunning   StepPhase = "Running"
	StepSucceeded StepPhase = "Succeeded"
	StepFailed    StepPhase = "Failed"
)

// StepStatus records the progress of a step. Step success is recorded here,
// never inferred from the existence of the Job.
type StepStatus struct {
	// name of the step.
	// +required
	Name string `json:"name"`

	// stage is create or delete.
	// +required
	// +kubebuilder:validation:Enum=create;delete
	Stage StepStage `json:"stage"`

	// phase of the step.
	// +required
	Phase StepPhase `json:"phase"`

	// jobName is the name of the Job that runs this step.
	// +optional
	JobName string `json:"jobName,omitempty"`

	// podName is the name of the Pod that ran last, for troubleshooting.
	// +optional
	PodName string `json:"podName,omitempty"`

	// attempts is the number of Jobs created for this step (retries included).
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// startTime is when the Job was created.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// completionTime is when the step finished.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// message carries the failure reason, if any.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	Message string `json:"message,omitempty"`
}

// Initialization is the v1beta2 contract initialization status.
type Initialization struct {
	// provisioned is true when the infrastructure is provisioned.
	// +optional
	Provisioned *bool `json:"provisioned,omitempty"`
}

// HostClaimRef references the JobMachine that claimed a JobHost.
type HostClaimRef struct {
	// name of the JobMachine.
	// +required
	Name string `json:"name"`

	// uid of the JobMachine.
	// +required
	UID types.UID `json:"uid"`
}
