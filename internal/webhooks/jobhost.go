package webhooks

import (
	"context"

	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1alpha1-jobhost,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=jobhosts,versions=v1alpha1,name=validation.jobhost.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// JobHostWebhook validates JobHost objects.
type JobHostWebhook struct{}

var _ admission.Validator[*infrav1.JobHost] = &JobHostWebhook{}

func (*JobHostWebhook) ValidateCreate(_ context.Context, h *infrav1.JobHost) (admission.Warnings, error) {
	return nil, validateJobHost(h)
}

func (*JobHostWebhook) ValidateUpdate(_ context.Context, _, h *infrav1.JobHost) (admission.Warnings, error) {
	return nil, validateJobHost(h)
}

func (*JobHostWebhook) ValidateDelete(_ context.Context, _ *infrav1.JobHost) (admission.Warnings, error) {
	return nil, nil
}

func validateJobHost(h *infrav1.JobHost) error {
	spec := field.NewPath("spec")
	var errs field.ErrorList
	for i, a := range h.Spec.Addresses {
		if a.Address == "" {
			errs = append(errs, field.Required(spec.Child("addresses").Index(i).Child("address"), "address must not be empty"))
		}
	}
	if c := h.Spec.Capacity; c != nil {
		p := spec.Child("capacity")
		errs = append(errs, positiveQuantity(p.Child("cpu"), c.CPU)...)
		errs = append(errs, positiveQuantity(p.Child("memory"), c.Memory)...)
		errs = append(errs, positiveQuantity(p.Child("disk"), c.Disk)...)
	}
	errs = append(errs, validateParams(spec.Child("vars"), h.Spec.Vars)...)
	return invalid("JobHost", h.Name, errs)
}
