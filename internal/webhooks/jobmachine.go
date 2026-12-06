package webhooks

import (
	"context"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1alpha1-jobmachine,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=jobmachines,versions=v1alpha1,name=validation.jobmachine.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// JobMachineWebhook validates JobMachine objects.
//
// The spec is intentionally not immutable: providerID is set after creation.
type JobMachineWebhook struct{}

var _ admission.Validator[*infrav1.JobMachine] = &JobMachineWebhook{}

func (*JobMachineWebhook) ValidateCreate(_ context.Context, m *infrav1.JobMachine) (admission.Warnings, error) {
	return nil, validateJobMachine(m)
}

func (*JobMachineWebhook) ValidateUpdate(_ context.Context, _, m *infrav1.JobMachine) (admission.Warnings, error) {
	return nil, validateJobMachine(m)
}

func (*JobMachineWebhook) ValidateDelete(_ context.Context, _ *infrav1.JobMachine) (admission.Warnings, error) {
	return nil, nil
}

func validateJobMachine(m *infrav1.JobMachine) error {
	return invalid("JobMachine", m.Name, ValidateMachineSpec(field.NewPath("spec"), &m.Spec))
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1alpha1-jobmachinetemplate,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=jobmachinetemplates,versions=v1alpha1,name=validation.jobmachinetemplate.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// JobMachineTemplateWebhook validates JobMachineTemplate objects and enforces
// immutability of spec.template, except for SSA dry-run requests issued by the
// CAPI topology controller.
type JobMachineTemplateWebhook struct{}

var _ admission.Validator[*infrav1.JobMachineTemplate] = &JobMachineTemplateWebhook{}

func (*JobMachineTemplateWebhook) ValidateCreate(_ context.Context, t *infrav1.JobMachineTemplate) (admission.Warnings, error) {
	return nil, validateJobMachineTemplate(t)
}

func (*JobMachineTemplateWebhook) ValidateUpdate(ctx context.Context, oldT, newT *infrav1.JobMachineTemplate) (admission.Warnings, error) {
	var errs field.ErrorList
	skip, err := skipImmutabilityChecks(ctx, newT)
	if err != nil {
		return nil, err
	}
	if !skip && !apiequality.Semantic.DeepEqual(oldT.Spec.Template, newT.Spec.Template) {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "template", "spec"), "JobMachineTemplate spec is immutable"))
	}
	errs = append(errs, ValidateMachineSpec(field.NewPath("spec", "template", "spec"), &newT.Spec.Template.Spec)...)
	return nil, invalid("JobMachineTemplate", newT.Name, errs)
}

func (*JobMachineTemplateWebhook) ValidateDelete(_ context.Context, _ *infrav1.JobMachineTemplate) (admission.Warnings, error) {
	return nil, nil
}

func validateJobMachineTemplate(t *infrav1.JobMachineTemplate) error {
	return invalid("JobMachineTemplate", t.Name, ValidateMachineSpec(field.NewPath("spec", "template", "spec"), &t.Spec.Template.Spec))
}
