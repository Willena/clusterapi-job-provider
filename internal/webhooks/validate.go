package webhooks

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	batchv1 "k8s.io/api/batch/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

func groupKind(kind string) schema.GroupKind {
	return schema.GroupKind{Group: infrav1.GroupVersion.Group, Kind: kind}
}

func invalid(kind, name string, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(groupKind(kind), name, errs)
}

// isDryRunRequest mirrors sigs.k8s.io/cluster-api/util/topology.IsDryRunRequest:
// the request is a dry-run and the object carries the topology dry-run annotation.
// It is reimplemented here to avoid depending on the whole cluster-api module.
func isDryRunRequest(req admission.Request, obj metav1.Object) bool {
	if req.DryRun == nil || !*req.DryRun || obj == nil {
		return false
	}
	_, ok := obj.GetAnnotations()[clusterv1.TopologyDryRunAnnotation]
	return ok
}

// skipImmutabilityChecks reports whether the request is an SSA dry-run issued
// by the CAPI topology controller.
func skipImmutabilityChecks(ctx context.Context, obj metav1.Object) (bool, error) {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return false, apierrors.NewBadRequest(fmt.Sprintf("expected an admission.Request inside context: %v", err))
	}
	return isDryRunRequest(req, obj), nil
}

func validateParams(path *field.Path, params map[string]string) field.ErrorList {
	var errs field.ErrorList
	for k := range params {
		if k == "" {
			errs = append(errs, field.Invalid(path, k, "param keys must not be empty"))
		}
	}
	return errs
}

func positiveQuantity(path *field.Path, q *resource.Quantity) field.ErrorList {
	if q != nil && q.Sign() <= 0 {
		return field.ErrorList{field.Invalid(path, q.String(), "must be greater than zero")}
	}
	return nil
}

func validateState(path *field.Path, state *infrav1.StateSpec) field.ErrorList {
	if state == nil {
		return nil
	}
	return positiveQuantity(path.Child("size"), &state.Size)
}

// ValidateSizing validates explicit machine sizing.
func ValidateSizing(path *field.Path, sizing *infrav1.MachineSizing) field.ErrorList {
	if sizing == nil {
		return nil
	}
	var errs field.ErrorList
	errs = append(errs, positiveQuantity(path.Child("cpu"), sizing.CPU)...)
	if sizing.CPU != nil && sizing.CPU.Sign() > 0 && sizing.CPU.MilliValue()%1000 != 0 {
		errs = append(errs, field.Invalid(path.Child("cpu"), sizing.CPU.String(), "must be a whole number of CPUs"))
	}
	errs = append(errs, positiveQuantity(path.Child("memory"), sizing.Memory)...)
	errs = append(errs, positiveQuantity(path.Child("disk"), sizing.Disk)...)

	names := map[string]struct{}{}
	for i := range sizing.ExtraDisks {
		d := sizing.ExtraDisks[i]
		p := path.Child("extraDisks").Index(i)
		if d.Name == "" {
			errs = append(errs, field.Required(p.Child("name"), "name must not be empty"))
		} else if _, dup := names[d.Name]; dup {
			errs = append(errs, field.Duplicate(p.Child("name"), d.Name))
		}
		names[d.Name] = struct{}{}
		errs = append(errs, positiveQuantity(p.Child("size"), &d.Size)...)
		errs = append(errs, validateParams(p.Child("params"), d.Params)...)
	}
	return errs
}

func validateSelector(path *field.Path, sel *metav1.LabelSelector) field.ErrorList {
	if sel == nil {
		return nil
	}
	if _, err := metav1.LabelSelectorAsSelector(sel); err != nil {
		return field.ErrorList{field.Invalid(path, sel, err.Error())}
	}
	return nil
}

// ValidateInlineJob validates an inline Job template (a step's job, or a JobTemplate's template).
func ValidateInlineJob(path *field.Path, job *batchv1.JobTemplateSpec) field.ErrorList {
	var errs field.ErrorList
	if len(job.Spec.Template.Spec.Containers) == 0 {
		errs = append(errs, field.Required(path.Child("spec", "template", "spec", "containers"), "at least one container is required"))
	}
	if job.Spec.TTLSecondsAfterFinished != nil {
		errs = append(errs, field.Forbidden(path.Child("spec", "ttlSecondsAfterFinished"),
			"ttlSecondsAfterFinished is not allowed: step success is recorded in status and a garbage-collected Job could be re-run"))
	}
	return errs
}

// ValidateSteps validates a list of steps for the given stage.
func ValidateSteps(path *field.Path, steps []infrav1.Step, stage infrav1.StepStage) field.ErrorList {
	var errs field.ErrorList
	names := map[string]struct{}{}
	for i := range steps {
		s := &steps[i]
		p := path.Index(i)

		if s.Name == "" {
			errs = append(errs, field.Required(p.Child("name"), "name must not be empty"))
		} else if _, dup := names[s.Name]; dup {
			errs = append(errs, field.Duplicate(p.Child("name"), s.Name))
		}
		names[s.Name] = struct{}{}

		switch {
		case s.TemplateRef != nil && s.Job != nil:
			errs = append(errs, field.Invalid(p, "", "exactly one of templateRef and job must be set"))
		case s.TemplateRef == nil && s.Job == nil:
			errs = append(errs, field.Required(p, "exactly one of templateRef and job must be set"))
		}
		if s.TemplateRef != nil && s.TemplateRef.Name == "" {
			errs = append(errs, field.Required(p.Child("templateRef", "name"), "name must not be empty"))
		}
		if s.Job != nil {
			errs = append(errs, ValidateInlineJob(p.Child("job"), s.Job)...)
			if s.OutputContainer != "" {
				found := false
				for _, c := range s.Job.Spec.Template.Spec.Containers {
					if c.Name == s.OutputContainer {
						found = true
						break
					}
				}
				if !found {
					errs = append(errs, field.Invalid(p.Child("outputContainer"), s.OutputContainer, "must name a container of the inline job"))
				}
			}
		}
		if s.Timeout != nil && s.Timeout.Duration <= 0 {
			errs = append(errs, field.Invalid(p.Child("timeout"), s.Timeout.Duration.String(), "must be greater than zero"))
		}
		if s.ContinueOnFailure && stage != infrav1.DeleteStage {
			errs = append(errs, field.Forbidden(p.Child("continueOnFailure"), "continueOnFailure is only allowed on delete steps"))
		}
		errs = append(errs, validateParams(p.Child("params"), s.Params)...)
	}
	return errs
}

// ValidateMachineSpec validates a JobMachineSpec (shared by JobMachine and JobMachineTemplate).
func ValidateMachineSpec(path *field.Path, spec *infrav1.JobMachineSpec) field.ErrorList {
	var errs field.ErrorList
	errs = append(errs, validateParams(path.Child("params"), spec.Params)...)
	if spec.HostSelector == nil && spec.Flavor == "" && spec.Resources == nil {
		errs = append(errs, field.Required(path.Child("flavor"),
			"a dynamic machine (no hostSelector) must set at least one of flavor or resources"))
	}
	errs = append(errs, validateSelector(path.Child("hostSelector"), spec.HostSelector)...)
	errs = append(errs, ValidateSizing(path.Child("resources"), spec.Resources)...)
	errs = append(errs, validateState(path.Child("state"), spec.State)...)
	errs = append(errs, infrav1.ValidateNodeMetadata(path.Child("nodeLabels"), path.Child("nodeTaints"), spec.NodeLabels, spec.NodeTaints)...)
	errs = append(errs, ValidateSteps(path.Child("create"), spec.Create, infrav1.CreateStage)...)
	errs = append(errs, ValidateSteps(path.Child("delete"), spec.Delete, infrav1.DeleteStage)...)
	return errs
}

// ValidateClusterSpec validates a JobClusterSpec (shared by JobCluster and JobClusterTemplate).
func ValidateClusterSpec(path *field.Path, spec *infrav1.JobClusterSpec) field.ErrorList {
	var errs field.ErrorList
	errs = append(errs, validateParams(path.Child("params"), spec.Params)...)

	ep := spec.ControlPlaneEndpoint
	epPath := path.Child("controlPlaneEndpoint")
	if ep.Host != "" || ep.Port != 0 {
		if ep.Host == "" {
			errs = append(errs, field.Required(epPath.Child("host"), "host is required when port is set"))
		}
		if ep.Port < 1 || ep.Port > 65535 {
			errs = append(errs, field.Invalid(epPath.Child("port"), ep.Port, "must be between 1 and 65535"))
		}
	}

	names := map[string]struct{}{}
	for i, fd := range spec.FailureDomains {
		p := path.Child("failureDomains").Index(i).Child("name")
		if fd.Name == "" {
			errs = append(errs, field.Required(p, "name must not be empty"))
			continue
		}
		if _, dup := names[fd.Name]; dup {
			errs = append(errs, field.Duplicate(p, fd.Name))
		}
		names[fd.Name] = struct{}{}
	}

	errs = append(errs, validateState(path.Child("state"), spec.State)...)
	errs = append(errs, ValidateSteps(path.Child("create"), spec.Create, infrav1.CreateStage)...)
	errs = append(errs, ValidateSteps(path.Child("delete"), spec.Delete, infrav1.DeleteStage)...)
	return errs
}
