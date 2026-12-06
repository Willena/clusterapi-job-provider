package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// JobClusterTemplateResource describes the data needed to create a JobCluster from a template.
type JobClusterTemplateResource struct {
	// spec is the JobCluster spec. It is immutable once the template is created.
	// +required
	Spec JobClusterSpec `json:"spec"`
}

// JobClusterTemplateSpec defines the desired state of JobClusterTemplate.
type JobClusterTemplateSpec struct {
	// +required
	Template JobClusterTemplateResource `json:"template"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=jobclustertemplates,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:metadata:labels="cluster.x-k8s.io/v1beta2=v1alpha1"

// JobClusterTemplate is the Schema for the jobclustertemplates API, needed for ClusterClass.
type JobClusterTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec JobClusterTemplateSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// JobClusterTemplateList contains a list of JobClusterTemplate.
type JobClusterTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JobClusterTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&JobClusterTemplate{}, &JobClusterTemplateList{})
}
