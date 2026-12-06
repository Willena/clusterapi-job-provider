package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// JobClusterSpec defines the desired state of JobCluster.
type JobClusterSpec struct {
	// controlPlaneEndpoint is the endpoint of the API server (for example a kube-vip VIP).
	// It is optional: the user may set it on the Cluster instead, or a create step may output it.
	// +optional
	ControlPlaneEndpoint clusterv1.APIEndpoint `json:"controlPlaneEndpoint,omitempty,omitzero"`

	// failureDomains lists the failure domains of the cluster. They are copied to status.failureDomains.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	FailureDomains []clusterv1.FailureDomain `json:"failureDomains,omitempty"`

	// params are passed to every step as CAPI_PARAM_<NAME>.
	// +optional
	Params map[string]string `json:"params,omitempty"`

	// state requests a per-cluster PVC mounted at /run/capi/state.
	// +optional
	State *StateSpec `json:"state,omitempty"`

	// create steps run in order, for example an IPAM reservation.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Create []Step `json:"create,omitempty"`

	// delete steps run in order when the cluster is deleted. They must be idempotent.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Delete []Step `json:"delete,omitempty"`
}

// JobClusterStatus defines the observed state of JobCluster.
type JobClusterStatus struct {
	// initialization.provisioned is the v1beta2 contract readiness flag.
	// +optional
	Initialization Initialization `json:"initialization,omitempty,omitzero"`

	// failureDomains of the cluster.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	FailureDomains []clusterv1.FailureDomain `json:"failureDomains,omitempty"`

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

	// conditions: Ready, Paused, StepsCompleted, StateReady.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GetConditions returns the conditions.
func (c *JobCluster) GetConditions() []metav1.Condition { return c.Status.Conditions }

// SetConditions sets the conditions.
func (c *JobCluster) SetConditions(cond []metav1.Condition) { c.Status.Conditions = cond }

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=jobclusters,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".spec.controlPlaneEndpoint.host"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:metadata:labels="cluster.x-k8s.io/v1beta2=v1alpha1"

// JobCluster is the Schema for the jobclusters API.
type JobCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   JobClusterSpec   `json:"spec,omitempty"`
	Status JobClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// JobClusterList contains a list of JobCluster.
type JobClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JobCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&JobCluster{}, &JobClusterList{})
}
