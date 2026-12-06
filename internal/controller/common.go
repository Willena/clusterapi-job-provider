// Package controller contains the reconcilers of the provider.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
	"github.com/willena/clusterapi-job-provider/internal/engine"
	"github.com/willena/clusterapi-job-provider/internal/pool"
)

const (
	// stepRequeueInterval is the safety-net requeue while a step Job runs. Jobs are owned by the object
	// and watched, so this only covers missed events.
	stepRequeueInterval = 15 * time.Second

	// noHostRequeueInterval is the requeue delay when no JobHost is available.
	noHostRequeueInterval = 30 * time.Second
)

// StepRunner is the part of the engine used by the controllers. *engine.Runner satisfies it.
type StepRunner interface {
	Reconcile(ctx context.Context, req engine.Request) (engine.Result, error)
	Cancel(ctx context.Context, owner client.Object, stage v1alpha1.StepStage) error
	EnsureStatePVC(ctx context.Context, owner client.Object, spec engine.StateRequest) (string, error)
	DeleteStatePVC(ctx context.Context, owner client.Object) error
}

// HostPool is the part of the pool used by the JobMachine controller. *pool.Claimer satisfies it.
type HostPool interface {
	Get(ctx context.Context, m *v1alpha1.JobMachine) (*v1alpha1.JobHost, error)
	Claim(ctx context.Context, m *v1alpha1.JobMachine) (*v1alpha1.JobHost, error)
	MarkReleasing(ctx context.Context, m *v1alpha1.JobMachine) error
	Release(ctx context.Context, m *v1alpha1.JobMachine, success bool, message string) error
}

var (
	_ StepRunner = (*engine.Runner)(nil)
	_ HostPool   = (*pool.Claimer)(nil)
)

// setCondition sets a condition on obj.
func setCondition(obj conditions.Setter, conditionType string, status metav1.ConditionStatus, reason, message string) {
	conditions.Set(obj, metav1.Condition{
		Type:    conditionType,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

// retryRequested reports whether the retry annotation holds a value that was not handled yet.
func retryRequested(annotations map[string]string, lastRetry string) (value string, requested bool) {
	value = annotations[v1alpha1.RetryAnnotation]
	return value, value != "" && value != lastRetry
}

// applyOutputs stores the outputs of the completed steps in outputs, by step name.
func applyOutputs(outputs map[string]map[string]string, completed []engine.CompletedStep) map[string]map[string]string {
	for _, c := range completed {
		if len(c.Output.Outputs) == 0 {
			continue
		}
		if outputs == nil {
			outputs = map[string]map[string]string{}
		}
		outputs[c.Name] = c.Output.Outputs
	}
	return outputs
}

// stepFailureMessage describes a failed step for conditions.
func stepFailureMessage(res engine.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "step %q failed", res.FailedStep)
	var details []string
	if res.FailedJob != "" {
		details = append(details, "job "+res.FailedJob)
	}
	if res.FailedPod != "" {
		details = append(details, "pod "+res.FailedPod)
	}
	if len(details) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(details, ", "))
	}
	if res.Message != "" {
		fmt.Fprintf(&b, ": %s", res.Message)
	}
	return b.String()
}

// stepsDone reports whether every step in steps has a Succeeded (or, for continueOnFailure steps, Failed)
// status in the given stage.
func stepsDone(steps []v1alpha1.Step, stage v1alpha1.StepStage, statuses []v1alpha1.StepStatus) bool {
	for _, s := range steps {
		found := false
		for _, st := range statuses {
			if st.Name != s.Name || st.Stage != stage {
				continue
			}
			found = st.Phase == v1alpha1.StepSucceeded || (st.Phase == v1alpha1.StepFailed && s.ContinueOnFailure)
			break
		}
		if !found {
			return false
		}
	}
	return true
}

// stageHasFailedStep reports whether a step of the stage has the Failed phase.
func stageHasFailedStep(stage v1alpha1.StepStage, statuses []v1alpha1.StepStatus) bool {
	for _, st := range statuses {
		if st.Stage == stage && st.Phase == v1alpha1.StepFailed {
			return true
		}
	}
	return false
}

// advanceSteps calls the runner again while it completes steps without having started the next one,
// instead of waiting for an extra reconcile. apply is called after every successful call and must store the result on the owner,
// so that the deferred patch persists the progress even if a later call fails.
func advanceSteps(ctx context.Context, runner StepRunner, maxCalls int, build func(first bool) engine.Request, apply func(first bool, res engine.Result)) (engine.Result, error) {
	var last engine.Result
	for i := 0; i <= maxCalls; i++ {
		res, err := runner.Reconcile(ctx, build(i == 0))
		if err != nil {
			return last, err
		}
		apply(i == 0, res)
		last = res
		if res.Done || res.Failed || res.Running || len(res.Completed) == 0 {
			break
		}
	}
	return last, nil
}

// mergeObserved copies the reported fields of the step output over the observed resources.
func mergeObserved(current *v1alpha1.ObservedResources, reported *engine.ReportedResources) *v1alpha1.ObservedResources {
	if reported == nil || (reported.CPU == nil && reported.Memory == nil && reported.Disk == nil) {
		return current
	}
	out := &v1alpha1.ObservedResources{}
	if current != nil {
		out = current.DeepCopy()
	}
	if reported.CPU != nil {
		out.CPU = ptr.To(reported.CPU.DeepCopy())
	}
	if reported.Memory != nil {
		out.Memory = ptr.To(reported.Memory.DeepCopy())
	}
	if reported.Disk != nil {
		out.Disk = ptr.To(reported.Disk.DeepCopy())
	}
	return out
}

// validateSteps validates a list of steps defensively (webhooks may be disabled).
func validateSteps(field string, steps []v1alpha1.Step) error {
	seen := map[string]bool{}
	for i, s := range steps {
		if s.Name == "" {
			return fmt.Errorf("%s[%d]: name is required", field, i)
		}
		if seen[s.Name] {
			return fmt.Errorf("%s[%d]: duplicate step name %q", field, i, s.Name)
		}
		seen[s.Name] = true
		if (s.TemplateRef == nil) == (s.Job == nil) {
			return fmt.Errorf("%s[%d] (%s): exactly one of templateRef and job must be set", field, i, s.Name)
		}
	}
	return nil
}

// validateState validates a state request.
func validateState(state *v1alpha1.StateSpec) error {
	if state != nil && state.Size.Sign() <= 0 {
		return errors.New("state.size must be positive")
	}
	return nil
}

func positive(field string, q *resource.Quantity) error {
	if q != nil && q.Sign() <= 0 {
		return fmt.Errorf("resources.%s must be positive", field)
	}
	return nil
}

// validateSizing validates the explicit sizing: quantities are positive and cpu is a whole number.
func validateSizing(s *v1alpha1.MachineSizing) error {
	if s == nil {
		return nil
	}
	for field, q := range map[string]*resource.Quantity{"cpu": s.CPU, "memory": s.Memory, "disk": s.Disk} {
		if err := positive(field, q); err != nil {
			return err
		}
	}
	if s.CPU != nil && s.CPU.MilliValue()%1000 != 0 {
		return errors.New("resources.cpu must be a whole number")
	}
	names := map[string]bool{}
	for i, d := range s.ExtraDisks {
		if d.Name == "" {
			return fmt.Errorf("resources.extraDisks[%d]: name is required", i)
		}
		if names[d.Name] {
			return fmt.Errorf("resources.extraDisks[%d]: duplicate disk name %q", i, d.Name)
		}
		names[d.Name] = true
		if d.Size.Sign() <= 0 {
			return fmt.Errorf("resources.extraDisks[%d] (%s): size must be positive", i, d.Name)
		}
	}
	return nil
}

// ownerMachineRef returns the name and UID of the Machine owner reference, if any.
func ownerMachineRef(meta metav1.ObjectMeta) (name string, uid string) {
	for _, ref := range meta.OwnerReferences {
		if ref.Kind == "Machine" && strings.HasPrefix(ref.APIVersion, clusterv1.GroupVersion.Group+"/") {
			return ref.Name, string(ref.UID)
		}
	}
	return "", ""
}

// hostFromRef fetches the JobHost referenced by name, returning nil when it does not exist.
func hostFromRef(ctx context.Context, c client.Client, namespace string, ref *corev1.LocalObjectReference) (*v1alpha1.JobHost, error) {
	if ref == nil || ref.Name == "" {
		return nil, nil
	}
	host := &v1alpha1.JobHost{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, host); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return host, nil
}
