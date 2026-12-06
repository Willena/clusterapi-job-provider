package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// JobMachineTemplateResource describes the data needed to create a JobMachine from a template.
type JobMachineTemplateResource struct {
	// spec is the JobMachine spec. It is immutable once the template is created.
	// +required
	Spec JobMachineSpec `json:"spec"`
}

// JobMachineTemplateSpec defines the desired state of JobMachineTemplate.
type JobMachineTemplateSpec struct {
	// +required
	Template JobMachineTemplateResource `json:"template"`
}

// JobMachineTemplateStatus defines the observed state of JobMachineTemplate.
// It is used for autoscaling from zero.
type JobMachineTemplateStatus struct {
	// capacity is the resources of a machine created from the template, derived from spec.template.spec.resources.
	// +optional
	Capacity corev1.ResourceList `json:"capacity,omitempty"`

	// nodeInfo is the architecture and operating system of the machines.
	// +optional
	NodeInfo *NodeInfo `json:"nodeInfo,omitempty"`

	// conditions of the template.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GetConditions returns the conditions.
func (m *JobMachineTemplate) GetConditions() []metav1.Condition { return m.Status.Conditions }

// SetConditions sets the conditions.
func (m *JobMachineTemplate) SetConditions(c []metav1.Condition) { m.Status.Conditions = c }

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=jobmachinetemplates,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:metadata:labels="cluster.x-k8s.io/v1beta2=v1alpha1"

// JobMachineTemplate is the Schema for the jobmachinetemplates API.
// Not to be confused with JobTemplate, which is a reusable Job definition.
type JobMachineTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   JobMachineTemplateSpec   `json:"spec,omitempty"`
	Status JobMachineTemplateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// JobMachineTemplateList contains a list of JobMachineTemplate.
type JobMachineTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JobMachineTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&JobMachineTemplate{}, &JobMachineTemplateList{})
}
