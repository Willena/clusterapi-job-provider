package webhooks

import (
	"context"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1alpha1-jobcluster,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=jobclusters,versions=v1alpha1,name=validation.jobcluster.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// JobClusterWebhook validates JobCluster objects.
type JobClusterWebhook struct{}

var _ admission.Validator[*infrav1.JobCluster] = &JobClusterWebhook{}

func (*JobClusterWebhook) ValidateCreate(_ context.Context, c *infrav1.JobCluster) (admission.Warnings, error) {
	return nil, validateJobCluster(c)
}

func (*JobClusterWebhook) ValidateUpdate(_ context.Context, _, c *infrav1.JobCluster) (admission.Warnings, error) {
	return nil, validateJobCluster(c)
}

func (*JobClusterWebhook) ValidateDelete(_ context.Context, _ *infrav1.JobCluster) (admission.Warnings, error) {
	return nil, nil
}

func validateJobCluster(c *infrav1.JobCluster) error {
	return invalid("JobCluster", c.Name, ValidateClusterSpec(field.NewPath("spec"), &c.Spec))
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1alpha1-jobclustertemplate,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=jobclustertemplates,versions=v1alpha1,name=validation.jobclustertemplate.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1

// JobClusterTemplateWebhook validates JobClusterTemplate objects and enforces
// immutability of spec.template, except for SSA dry-run requests issued by the
// CAPI topology controller.
type JobClusterTemplateWebhook struct{}

var _ admission.Validator[*infrav1.JobClusterTemplate] = &JobClusterTemplateWebhook{}

func (*JobClusterTemplateWebhook) ValidateCreate(_ context.Context, t *infrav1.JobClusterTemplate) (admission.Warnings, error) {
	return nil, invalid("JobClusterTemplate", t.Name, ValidateClusterSpec(field.NewPath("spec", "template", "spec"), &t.Spec.Template.Spec))
}

func (*JobClusterTemplateWebhook) ValidateUpdate(ctx context.Context, oldT, newT *infrav1.JobClusterTemplate) (admission.Warnings, error) {
	var errs field.ErrorList
	skip, err := skipImmutabilityChecks(ctx, newT)
	if err != nil {
		return nil, err
	}
	if !skip && !apiequality.Semantic.DeepEqual(oldT.Spec.Template, newT.Spec.Template) {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "template", "spec"), "JobClusterTemplate spec is immutable"))
	}
	errs = append(errs, ValidateClusterSpec(field.NewPath("spec", "template", "spec"), &newT.Spec.Template.Spec)...)
	return nil, invalid("JobClusterTemplate", newT.Name, errs)
}

func (*JobClusterTemplateWebhook) ValidateDelete(_ context.Context, _ *infrav1.JobClusterTemplate) (admission.Warnings, error) {
	return nil, nil
}
