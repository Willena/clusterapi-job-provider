package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// HostCapacity is the fixed size of a pre-provisioned host.
type HostCapacity struct {
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// +optional
	Disk *resource.Quantity `json:"disk,omitempty"`
}

// JobHostSpec defines one pre-provisioned host of the pool.
type JobHostSpec struct {
	// addresses of the host.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	Addresses []clusterv1.MachineAddress `json:"addresses,omitempty"`

	// failureDomain of the host.
	// +optional
	FailureDomain string `json:"failureDomain,omitempty"`

	// capacity is the size of the host. A host without capacity only matches machines that set no resources.
	// +optional
	Capacity *HostCapacity `json:"capacity,omitempty"`

	// vars are free-form variables passed to the Jobs as CAPI_HOST_VAR_<KEY>.
	// +optional
	Vars map[string]string `json:"vars,omitempty"`

	// credentialsRef references a Secret mounted at /run/capi/host-credentials in the Jobs.
	// +optional
	CredentialsRef *corev1.LocalObjectReference `json:"credentialsRef,omitempty"`
}

// HostPhase is the state of a JobHost.
// +kubebuilder:validation:Enum=Available;Claimed;Releasing;Quarantined
type HostPhase string

const (
	// HostAvailable hosts can be claimed.
	HostAvailable HostPhase = "Available"
	// HostClaimed hosts are used by a JobMachine.
	HostClaimed HostPhase = "Claimed"
	// HostReleasing hosts are being reset by delete steps.
	HostReleasing HostPhase = "Releasing"
	// HostQuarantined hosts failed to be released. They are never reused until a human fixes them.
	HostQuarantined HostPhase = "Quarantined"
)

// JobHostStatus defines the observed state of JobHost.
type JobHostStatus struct {
	// phase of the host. An empty phase is treated as Available.
	// +optional
	Phase HostPhase `json:"phase,omitempty"`

	// claimRef references the JobMachine that claimed the host.
	// +optional
	ClaimRef *HostClaimRef `json:"claimRef,omitempty"`

	// message carries the reason of a quarantine.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=jobhosts,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Claim",type="string",JSONPath=".status.claimRef.name"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:metadata:labels="cluster.x-k8s.io/v1beta2=v1alpha1"

// JobHost is one pre-provisioned host of the pool. A pool is a set of JobHosts selected by label.
type JobHost struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   JobHostSpec   `json:"spec,omitempty"`
	Status JobHostStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// JobHostList contains a list of JobHost.
type JobHostList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JobHost `json:"items"`
}

func init() {
	SchemeBuilder.Register(&JobHost{}, &JobHostList{})
}
