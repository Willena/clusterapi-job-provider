package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

const (
	maxNameLength        = 63
	defaultBackoffLimit  = int32(2)
	defaultTerminationFn = "/dev/termination-log"
)

// stepFailure is a permanent problem with a step definition (missing template, no container, ...).
// The step goes to Failed with this message instead of Reconcile returning an error.
type stepFailure struct{ msg string }

func (e *stepFailure) Error() string { return e.msg }

// JobName returns the deterministic name of the Job running a step: <ownerName>-<stage>-<step>.
// Names longer than 63 characters are truncated and suffixed with a short hash of the full name.
func JobName(ownerName string, stage v1alpha1.StepStage, step string) string {
	return shorten(fmt.Sprintf("%s-%s-%s", ownerName, stage, step))
}

// shorten makes name a valid DNS label of at most 63 characters. A name that is already valid is returned as is.
func shorten(name string) string {
	if len(name) <= maxNameLength && isDNSLabel(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := hex.EncodeToString(sum[:])[:8]
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	prefix := b.String()
	if len(prefix) > maxNameLength-len(suffix)-1 {
		prefix = prefix[:maxNameLength-len(suffix)-1]
	}
	prefix = strings.Trim(prefix, "-")
	if prefix == "" {
		return suffix
	}
	return prefix + "-" + suffix
}

func isDNSLabel(s string) bool {
	if s == "" || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

// labelValue makes a name usable as a label value (at most 63 characters).
func labelValue(name string) string {
	if len(name) <= maxNameLength {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := hex.EncodeToString(sum[:])[:8]
	prefix := strings.Trim(name[:maxNameLength-len(suffix)-1], "-_.")
	return prefix + "-" + suffix
}

// ownerLabel returns the label key and value identifying the Jobs and PVCs of an owner.
func ownerLabel(owner client.Object) (string, string) {
	key := v1alpha1.MachineNameLabel
	if _, ok := owner.(*v1alpha1.JobCluster); ok {
		key = v1alpha1.ClusterObjectNameLabel
	}
	return key, labelValue(owner.GetName())
}

// resolvedStep is a step whose Job definition and default params were looked up.
type resolvedStep struct {
	template      batchv1.JobTemplateSpec
	defaultParams map[string]string
}

func (r *Runner) resolveStep(ctx context.Context, namespace string, step v1alpha1.Step) (*resolvedStep, error) {
	switch {
	case step.TemplateRef != nil && step.Job != nil:
		return nil, &stepFailure{fmt.Sprintf("step %q sets both templateRef and job", step.Name)}
	case step.TemplateRef != nil:
		var jt v1alpha1.JobTemplate
		key := client.ObjectKey{Namespace: namespace, Name: step.TemplateRef.Name}
		if err := r.Client.Get(ctx, key, &jt); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, &stepFailure{fmt.Sprintf("JobTemplate %q referenced by step %q not found in namespace %q", key.Name, step.Name, namespace)}
			}
			return nil, fmt.Errorf("getting JobTemplate %s: %w", key, err)
		}
		return &resolvedStep{template: *jt.Spec.Template.DeepCopy(), defaultParams: jt.Spec.DefaultParams}, nil
	case step.Job != nil:
		return &resolvedStep{template: *step.Job.DeepCopy()}, nil
	default:
		return nil, &stepFailure{fmt.Sprintf("step %q sets neither templateRef nor job", step.Name)}
	}
}

// mergeMaps applies the precedence JobTemplate.defaultParams < owner params < step params.
func mergeMaps(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// BuildJob builds the Job of a step without creating it. It returns an error for a missing JobTemplate or
// an invalid step definition.
func (r *Runner) BuildJob(ctx context.Context, req Request, step v1alpha1.Step) (*batchv1.Job, error) {
	if req.Owner == nil || req.Scheme == nil {
		return nil, errors.New("request needs an Owner and a Scheme")
	}
	rs, err := r.resolveStep(ctx, req.Owner.GetNamespace(), step)
	if err != nil {
		return nil, err
	}
	params := mergeMaps(rs.defaultParams, req.OwnerParams, step.Params)

	job := &batchv1.Job{
		ObjectMeta: *rs.template.ObjectMeta.DeepCopy(),
		Spec:       rs.template.Spec,
	}
	if len(job.Spec.Template.Spec.Containers) == 0 {
		return nil, &stepFailure{fmt.Sprintf("the Job of step %q has no container", step.Name)}
	}
	job.Name = JobName(req.Owner.GetName(), req.Stage, step.Name)
	job.GenerateName = ""
	job.Namespace = req.Owner.GetNamespace()
	// Server-populated or identity fields never come from a template.
	job.UID, job.ResourceVersion, job.Generation = "", "", 0
	job.OwnerReferences, job.Finalizers, job.ManagedFields = nil, nil, nil

	ownerKey, ownerValue := ownerLabel(req.Owner)
	labels := map[string]string{
		ownerKey:            ownerValue,
		v1alpha1.StageLabel: string(req.Stage),
		v1alpha1.StepLabel:  step.Name,
	}
	job.Labels = mergeMaps(job.Labels, labels)
	job.Spec.Template.Labels = mergeMaps(job.Spec.Template.Labels, labels)

	spec := &job.Spec
	spec.Selector, spec.ManualSelector = nil, nil
	spec.TTLSecondsAfterFinished = nil
	if spec.BackoffLimit == nil {
		b := defaultBackoffLimit
		spec.BackoffLimit = &b
	}
	if step.Timeout != nil && step.Timeout.Duration > 0 {
		secs := int64(math.Ceil(step.Timeout.Seconds()))
		spec.ActiveDeadlineSeconds = &secs
	}

	pod := &spec.Template.Spec
	pod.RestartPolicy = corev1.RestartPolicyNever
	if pod.ServiceAccountName == "" && pod.DeprecatedServiceAccount == "" && pod.AutomountServiceAccountToken == nil {
		f := false
		pod.AutomountServiceAccountToken = &f
	}
	for i := range pod.InitContainers {
		defaultTerminationPath(&pod.InitContainers[i])
	}
	for i := range pod.Containers {
		defaultTerminationPath(&pod.Containers[i])
	}

	injectEnvAndVolumes(pod, req, step, params)

	if err := controllerutil.SetControllerReference(req.Owner, job, req.Scheme); err != nil {
		return nil, fmt.Errorf("setting owner reference on Job: %w", err)
	}
	return job, nil
}

func defaultTerminationPath(c *corev1.Container) {
	if c.TerminationMessagePath == "" {
		c.TerminationMessagePath = defaultTerminationFn
	}
}
