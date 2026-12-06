package webhooks

import (
	"context"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1alpha1-jobtemplate,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=jobtemplates,versions=v1alpha1,name=validation.jobtemplate.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// JobTemplateWebhook validates JobTemplate objects. The spec is immutable so
// that recipe changes go through new templates and a rollout.
type JobTemplateWebhook struct{}

var _ admission.Validator[*infrav1.JobTemplate] = &JobTemplateWebhook{}

func validateJobTemplate(t *infrav1.JobTemplate) field.ErrorList {
	spec := field.NewPath("spec")
	errs := validateParams(spec.Child("defaultParams"), t.Spec.DefaultParams)
	return append(errs, ValidateInlineJob(spec.Child("template"), &t.Spec.Template)...)
}

func (*JobTemplateWebhook) ValidateCreate(_ context.Context, t *infrav1.JobTemplate) (admission.Warnings, error) {
	return nil, invalid("JobTemplate", t.Name, validateJobTemplate(t))
}

func (*JobTemplateWebhook) ValidateUpdate(_ context.Context, oldT, newT *infrav1.JobTemplate) (admission.Warnings, error) {
	var errs field.ErrorList
	if !apiequality.Semantic.DeepEqual(oldT.Spec, newT.Spec) {
		errs = append(errs, field.Forbidden(field.NewPath("spec"), "JobTemplate spec is immutable"))
	}
	errs = append(errs, validateJobTemplate(newT)...)
	return nil, invalid("JobTemplate", newT.Name, errs)
}

func (*JobTemplateWebhook) ValidateDelete(_ context.Context, _ *infrav1.JobTemplate) (admission.Warnings, error) {
	return nil, nil
}
