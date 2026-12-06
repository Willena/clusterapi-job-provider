package v1alpha1

import (
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// JobTemplateSpec defines a reusable Job definition.
// Not to be confused with JobMachineTemplate, which is the CAPI template of JobMachine objects.
type JobTemplateSpec struct {
	// defaultParams are the lowest-precedence parameters.
	// +optional
	DefaultParams map[string]string `json:"defaultParams,omitempty"`

	// template is the Job to run.
	// +required
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Template batchv1.JobTemplateSpec `json:"template"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=jobtemplates,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:metadata:labels="cluster.x-k8s.io/v1beta2=v1alpha1"

// JobTemplate is a reusable Job definition referenced from steps. Its spec is immutable.
// Not to be confused with JobMachineTemplate.
type JobTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec JobTemplateSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// JobTemplateList contains a list of JobTemplate.
type JobTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []JobTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&JobTemplate{}, &JobTemplateList{})
}
