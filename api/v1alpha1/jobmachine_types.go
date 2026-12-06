package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// JobMachineSpec defines the desired state of JobMachine.
// +kubebuilder:validation:XValidation:rule="has(self.hostSelector) || has(self.flavor) || has(self.resources)",message="a dynamic machine (no hostSelector) must set at least one of flavor or resources"
type JobMachineSpec struct {
	// providerID is the provider ID of the node, set by the controller (job://<namespace>/<machine-name> by default).
	// +optional
	ProviderID string `json:"providerID,omitempty"`

	// params are passed to every step as CAPI_PARAM_<NAME>.
	// +optional
	Params map[string]string `json:"params,omitempty"`

	// flavor is an opaque size name, for example a CloudBolt size or option.
	// +optional
	Flavor string `json:"flavor,omitempty"`

	// resources is an explicit sizing. In pool mode it is the minimum capacity required of a host.
	// +optional
	Resources *MachineSizing `json:"resources,omitempty"`

	// nodeLabels are the labels the kubelet registers the Node with. They reach the step Jobs as CAPI_NODE_LABELS
	// ("k=v,k=v") and, for a JobMachineTemplate referenced by an autoscaled MachineDeployment, the controller mirrors
	// them into the cluster-autoscaler capacity annotation so that scale-from-zero knows them.
	// The kubelet refuses labels in the kubernetes.io and k8s.io namespaces other than a small allowed set:
	// use the MachineDeployment template labels (node.cluster.x-k8s.io/ prefix) for those.
	// +optional
	// +kubebuilder:validation:MaxProperties=64
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`

	// nodeTaints are the taints the kubelet registers the Node with. They reach the step Jobs as CAPI_NODE_TAINTS
	// ("k=v:Effect,k=v:Effect") and are mirrored like nodeLabels.
	// +optional
	// +listType=map
	// +listMapKey=key
	// +listMapKey=effect
	// +kubebuilder:validation:MaxItems=64
	NodeTaints []NodeTaint `json:"nodeTaints,omitempty"`

	// hostSelector selects JobHosts from the pool (pool mode).
	// +optional
	HostSelector *metav1.LabelSelector `json:"hostSelector,omitempty"`

	// state requests a per-machine PVC mounted at /run/capi/state.
	// +optional
	State *StateSpec `json:"state,omitempty"`

	// create steps run in order until the machine is provisioned.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Create []Step `json:"create,omitempty"`

	// delete steps run in order when the machine is deleted. They must be idempotent.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Delete []Step `json:"delete,omitempty"`
}

// JobMachineStatus defines the observed state of JobMachine.
type JobMachineStatus struct {
	// initialization.provisioned is the v1beta2 contract readiness flag.
	// +optional
	Initialization Initialization `json:"initialization,omitempty,omitzero"`

	// addresses of the machine.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	Addresses []clusterv1.MachineAddress `json:"addresses,omitempty"`

	// failureDomain of the machine.
	// +optional
	FailureDomain string `json:"failureDomain,omitempty"`

	// hostRef references the claimed JobHost (pool mode).
	// +optional
	HostRef *corev1.LocalObjectReference `json:"hostRef,omitempty"`

	// resources is the observed size, if reported by a step.
	// +optional
	Resources *ObservedResources `json:"resources,omitempty"`

	// statePVC is the name of the state PVC.
	// +optional
	StatePVC string `json:"statePVC,omitempty"`

	// steps records the progress of every step.
	// +optional
	// +listType=atomic
	Steps []StepStatus `json:"steps,omitempty"`

	// outputs holds the outputs of the succeeded steps, by step name.
	// +optional
	Outputs map[string]map[string]string `json:"outputs,omitempty"`

	// lastRetry is the last handled value of the retry annotation.
	// +optional
	LastRetry string `json:"lastRetry,omitempty"`

	// conditions: Ready, Paused, HostClaimed, StateReady, StepsCompleted.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GetConditions returns the conditions.
func (m *JobMachine) GetConditions() []metav1.Condition { return m.Status.Conditions }

// SetConditions sets the conditions.
func (m *JobMachine) SetConditions(c []metav1.Condition) { m.Status.Conditions = c }

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=jobmachines,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="ProviderID",type="string",JSONPath=".spec.providerID"
// +kubebuilder:printcolumn:name="Host",type="string",JSONPath=".status.hostRef.name"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:metadata:labels="cluster.x-k8s.io/v1beta2=v1alpha1"

// JobMachine is the Schema for the jobmachines API.
type JobMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   JobMachineSpec   `json:"spec,omitempty"`
	Status JobMachineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// JobMachineList contains a list of JobMachine.
type JobMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JobMachine `json:"items"`
}

func init() {
	SchemeBuilder.Register(&JobMachine{}, &JobMachineList{})
}
